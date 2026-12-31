// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// claimWait is how long a claim stands before the address may be used: a node that wants it too has answered by then.
const claimWait = 250 * time.Millisecond

// sendBudget is the longest a frame the node sends by itself waits for the bus.
const sendBudget = 200 * time.Millisecond

// claimAgain is how long after a claim that could not be sent it is sent again.
const claimAgain = time.Second

// awayAfter is how long the device that has the node's address is not heard before the node asks for the address again.
const awayAfter = 10 * time.Second

// The addresses a node may choose from by itself.
const firstFree, lastFree = 128, 247

// ErrNoAddress: the node has no address, so it can send nothing.
var ErrNoAddress = errors.New("no address on the J1939 network")

// Config is what a node is.
type Config struct {
	// Listen: it only listens. It has no address, sends nothing, and still hears every message, also the long ones
	// others send to each other.
	Listen  bool
	Name    Name
	Address uint8 // the one it wants, 0 to 253
	// MaxMessage is the longest message it takes, in bytes (0: 65536). A longer one is refused or passed over.
	MaxMessage int
	// OnMessage gets every message on the network, whoever it is for, but not the frames of the transport protocols nor
	// what the node sends itself. It is called in the order they came, and must not wait.
	OnMessage func(Message)
	// Answer gives the bytes of a group the node was asked for; false: it does not have it. No bytes: a request to do
	// something (to clear its faults), which it did. Nil: it has none. It is called as OnMessage is, and must not wait.
	Answer func(pgn uint32) ([]byte, bool)
}

// Peer is another node on the network.
type Peer struct {
	Address uint8
	// Name is the one it claimed the address with; Claimed is false when it only was heard.
	Name    Name
	Claimed bool
	Heard   time.Time
}

// Node is on the network until it is closed or its bus is.
type Node struct {
	bus *canbus.Bus
	sub *canbus.Subscription
	cfg Config
	max int

	run  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu       sync.Mutex
	address  uint8 // Null without one
	settled  bool  // the claim stood
	claim    int   // counts the claims, so that an older one's time does not settle a newer
	settling chan struct{}
	lost     error
	peers    map[uint8]*Peer
	in       map[session]*incoming
	out      map[session]chan control
	turns    map[session]chan struct{}
	outbox   chan canbus.Frame
	answers  map[answer]bool // the ones on their way
}

// answer is what somebody is sent who asked: a group, or whether the node has it or did it.
type answer struct {
	pgn uint32
	dst uint8
	ack bool
}

// Start puts a node on a bus. It returns when the node has an address, or listens. The bus stays the caller's.
func Start(ctx context.Context, bus *canbus.Bus, cfg Config) (*Node, error) {
	if !cfg.Listen && cfg.Address >= Null {
		return nil, fmt.Errorf("an address is 0 to 253, not %d", cfg.Address)
	}
	sub, err := bus.Subscribe(canbus.WithoutEcho(), canbus.WithQueueSize(4096),
		canbus.WithFilters(canbus.FilterSet{Filters: []canbus.Filter{{Format: canbus.FormatExtended, Remote: canbus.RemoteDataOnly}}}))
	if err != nil {
		return nil, err
	}
	n := &Node{bus: bus, sub: sub, cfg: cfg, max: cfg.MaxMessage, address: Null, peers: map[uint8]*Peer{},
		in: map[session]*incoming{}, out: map[session]chan control{}, turns: map[session]chan struct{}{}, answers: map[answer]bool{}, outbox: make(chan canbus.Frame, 64)}
	if n.max == 0 {
		n.max = 1 << 16
	}
	n.run, n.stop = context.WithCancel(context.Background())
	n.wg.Go(n.receive)
	n.wg.Go(n.post)
	if cfg.Listen {
		return n, nil
	}
	if err := n.join(ctx); err != nil {
		n.Close()
		return nil, err
	}
	return n, nil
}

// join asks who is there, then claims an address and waits until the claim stands.
func (n *Node) join(ctx context.Context) error {
	ask := make([]byte, 3)
	putPGN(ask, PGNAddressClaim)
	if err := n.frame(ctx, 6, PGNRequest, Broadcast, Null, ask); err != nil {
		return err
	}
	if err := wait(ctx, claimWait); err != nil {
		return err
	}
	n.mu.Lock()
	n.settling = make(chan struct{})
	want := n.cfg.Address
	if p := n.peers[want]; p != nil && p.Claimed && p.Name <= n.cfg.Name {
		want = n.free()
	}
	n.take(want)
	n.mu.Unlock()
	for {
		n.mu.Lock()
		done, lost, ch := n.settled, n.lost, n.settling
		n.mu.Unlock()
		if lost != nil {
			return lost
		}
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-n.run.Done():
			return n.gone()
		case <-n.bus.Done():
			return n.gone()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// free is an address nobody has, Null when there is none or the node may not choose. n.mu is held.
func (n *Node) free() uint8 {
	if !n.cfg.Name.Identity().Arbitrary {
		return Null
	}
	for a := firstFree; a <= lastFree; a++ {
		if n.peers[uint8(a)] == nil {
			return uint8(a)
		}
	}
	return Null
}

// take claims an address, or with Null says that the node has none. n.mu is held.
func (n *Node) take(a uint8) {
	n.claim++
	n.address, n.settled, n.lost = a, false, nil
	if a == Null {
		n.lost = fmt.Errorf("%w: another device has address %d and goes before it", ErrNoAddress, n.cfg.Address)
	}
	this := n.claim
	n.wg.Go(func() {
		for n.claims(this, a) {
			if wait(n.run, claimAgain) != nil {
				return
			}
		}
		if a == Null {
			n.again(this)
		}
	})
}

// again has a node that lost its address claim one when it can: its own, when who has it was not heard for a while (one
// that is there and quiet claims it again, and keeps it), or one that became free.
func (n *Node) again(this int) {
	for wait(n.run, claimAgain) == nil {
		n.mu.Lock()
		if this != n.claim {
			n.mu.Unlock()
			return
		}
		want := n.cfg.Address
		if p := n.peers[want]; p != nil && time.Since(p.Heard) < awayAfter {
			want = n.free()
		}
		if want != Null {
			n.take(want)
			n.mu.Unlock()
			return
		}
		n.mu.Unlock()
	}
}

// claims sends the claim and lets it stand; true: it was not sent (the bus is busy or has a fault), and is to be sent
// again. Until then the node has no address, for that reason.
func (n *Node) claims(this int, a uint8) (again bool) {
	n.mu.Lock()
	current := this == n.claim
	n.mu.Unlock()
	if !current {
		return false
	}
	ctx, cancel := context.WithTimeout(n.run, sendBudget)
	err := n.frame(ctx, 6, PGNAddressClaim, Broadcast, a, n.cfg.Name.bytes())
	cancel()
	sent := err == nil
	if !sent {
		err = fmt.Errorf("address %d could not be claimed: %w", a, err)
	} else if a != Null {
		err = wait(n.run, claimWait)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if this != n.claim {
		return false
	}
	if a != Null {
		n.settled, n.lost = err == nil, err
	}
	close(n.settling)
	n.settling = make(chan struct{})
	return !sent && a != Null && n.run.Err() == nil && n.bus.Err() == nil
}

// Address is the node's address; an error when it has none (now).
func (n *Node) Address() (uint8, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.cfg.Listen:
		return Null, fmt.Errorf("%w: it only listens", ErrNoAddress)
	case n.lost != nil:
		return Null, n.lost
	case !n.settled:
		return Null, fmt.Errorf("%w yet", ErrNoAddress)
	}
	return n.address, nil
}

// Peers are the other nodes, by address.
func (n *Node) Peers() []Peer {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]Peer, 0, len(n.peers))
	for _, p := range n.peers {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b Peer) int { return int(a.Address) - int(b.Address) })
	return out
}

// Close takes the node off the network; its bus stays open.
func (n *Node) Close() {
	n.stop()
	_ = n.sub.Close()
	n.wg.Wait()
	n.mu.Lock()
	defer n.mu.Unlock()
	for k, s := range n.in {
		s.timer.Stop()
		delete(n.in, k)
	}
}

func (n *Node) gone() error {
	if err := n.bus.Err(); err != nil {
		return err
	}
	return canbus.ErrClosed
}

// frame sends one frame.
func (n *Node) frame(ctx context.Context, priority uint8, pgn uint32, dst, src uint8, data []byte) error {
	f, err := canbus.NewExtended(canbus.ID(join(priority, pgn, dst, src)), data)
	if err != nil {
		return err
	}
	return n.bus.Send(ctx, &f)
}

// post sends what the transport protocols say, in order, beside the receiver.
func (n *Node) post() {
	for {
		select {
		case f := <-n.outbox:
			ctx, cancel := context.WithTimeout(n.run, sendBudget)
			_ = n.bus.Send(ctx, &f) // it is missed: the message ends by its time
			cancel()
		case <-n.run.Done():
			return
		}
	}
}

func (n *Node) receive() {
	for {
		f, err := n.sub.Receive(n.run)
		if err != nil {
			return
		}
		n.take1(uint32(f.ID), f.Data[:min(f.Len, 8)], canlink.Received(f.Timestamp))
	}
}

// take1 takes one frame in.
func (n *Node) take1(id uint32, data []byte, at time.Time) {
	priority, pgn, dst, src := split(id)
	if pgn>>16 == 3 { // both page bits: diagnostics of ISO 15765, no parameter group
		return
	}
	n.mu.Lock()
	n.heard(src, at)
	mine := !n.cfg.Listen && dst == n.address && n.address != Null
	n.mu.Unlock()
	switch pgn {
	case PGNTPControl, PGNETPControl:
		if len(data) == 8 {
			n.control(pgn == PGNETPControl, priority, dst, src, mine, data, at)
		}
		return
	case PGNTPData, PGNETPData:
		if len(data) == 8 {
			n.data(pgn == PGNETPData, dst, src, data, at)
		}
		return
	}
	n.deliver(Message{PGN: pgn, Priority: priority, Src: src, Dst: dst, Data: slices.Clone(data), At: at}, mine)
}

func (n *Node) heard(src uint8, at time.Time) {
	if src >= Null {
		return
	}
	p := n.peers[src]
	if p == nil {
		p = &Peer{Address: src}
		n.peers[src] = p
	}
	p.Heard = at
}

// deliver acts on a whole message and hands it on.
func (n *Node) deliver(m Message, mine bool) {
	switch {
	case m.PGN == PGNAddressClaim && len(m.Data) == 8:
		n.claimed(m.Src, nameOf(m.Data))
	case m.PGN == PGNRequest && len(m.Data) >= 3 && !n.cfg.Listen && (mine || m.Dst == Broadcast):
		n.asked(pgnAt(m.Data), m.Src, m.Dst)
	case m.PGN == PGNCommanded && len(m.Data) >= 9 && !n.cfg.Listen && nameOf(m.Data) == n.cfg.Name && m.Data[8] < Null && n.cfg.Name.Identity().Arbitrary:
		n.mu.Lock()
		if n.address != m.Data[8] {
			n.take(m.Data[8])
		}
		n.mu.Unlock()
	}
	if n.cfg.OnMessage != nil {
		n.cfg.OnMessage(m)
	}
}

// claimed: another node claims an address. The lower name keeps it.
func (n *Node) claimed(src uint8, name Name) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for a, p := range n.peers { // it has moved
		if a != src && p.Claimed && p.Name == name {
			delete(n.peers, a)
		}
	}
	if src >= Null {
		return
	}
	if p := n.peers[src]; p != nil {
		p.Name, p.Claimed = name, true
	}
	if n.cfg.Listen || src != n.address {
		return
	}
	if n.cfg.Name < name {
		if !n.settled {
			n.take(src)
			return
		}
		n.replying(answer{PGNAddressClaim, Broadcast, false}, func(ctx context.Context) error {
			err := n.saysIt(src)(ctx) // the other one gives way
			if err != nil {           // and does not know that it should: the address is in doubt until it was told
				n.mu.Lock()
				defer n.mu.Unlock()
				if n.settled && n.address == src {
					n.take(src)
				}
			}
			return err
		})
		return
	}
	n.take(n.free())
}

// asked: somebody asks for a group. Only a node asked by name says that it does not have it.
func (n *Node) asked(pgn uint32, from, to uint8) {
	n.mu.Lock()
	address, settled := n.address, n.settled
	n.mu.Unlock()
	if pgn == PGNAddressClaim {
		if address != Null && !settled {
			return // the claim is on its way
		}
		n.reply(answer{PGNAddressClaim, Broadcast, false}, n.saysIt(address))
		return
	}
	if !settled {
		return
	}
	var data []byte
	ok := false
	if n.cfg.Answer != nil {
		data, ok = n.cfg.Answer(pgn)
	}
	acknowledge := func(control byte) {
		if to == Broadcast {
			return
		}
		n.reply(answer{pgn, from, true}, func(ctx context.Context) error {
			b := []byte{control, 0xFF, 0xFF, 0xFF, from, 0, 0, 0}
			putPGN(b[5:], pgn)
			return n.frame(ctx, 6, PGNAck, Broadcast, address, b)
		})
	}
	switch {
	case ok && len(data) == 0:
		acknowledge(0)
	case ok:
		dst := to
		if to != Broadcast && (ToOne(pgn) || len(data) > 8) {
			dst = from
		} else {
			dst = Broadcast
		}
		n.reply(answer{pgn, dst, false}, func(context.Context) error {
			return n.Send(n.run, Message{PGN: pgn, Priority: 6, Dst: dst, Data: data})
		})
	default:
		acknowledge(1)
	}
}

// reply sends beside the receiver, which must not wait for the bus. While an answer is on its way, the same one is not
// sent again: a long one takes longer than some wait before they ask again.
func (n *Node) reply(a answer, send func(context.Context) error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.replying(a, send)
}

// saysIt sends the claim of an address the node has.
func (n *Node) saysIt(address uint8) func(context.Context) error {
	return func(ctx context.Context) error {
		return n.frame(ctx, 6, PGNAddressClaim, Broadcast, address, n.cfg.Name.bytes())
	}
}

// replying is reply with n.mu held.
func (n *Node) replying(a answer, send func(context.Context) error) {
	if n.run.Err() != nil || n.answers[a] {
		return
	}
	n.answers[a] = true
	n.wg.Go(func() {
		defer func() {
			n.mu.Lock()
			delete(n.answers, a)
			n.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(n.run, sendBudget)
		defer cancel()
		_ = send(ctx) // who asked asks again
	})
}

// Request asks dst (or Broadcast, everybody) for a group. The answer comes as a message; one who does not have it answers
// with PGNAck when it was asked by its address.
func (n *Node) Request(ctx context.Context, pgn uint32, dst uint8) error {
	b := make([]byte, 3)
	putPGN(b, pgn)
	return n.Send(ctx, Message{PGN: PGNRequest, Priority: 6, Dst: dst, Data: b})
}

// Refusal reads a PGNAck: the group it is about, and what is wrong (nil: it was accepted).
func Refusal(m Message) (pgn uint32, err error) {
	if m.PGN != PGNAck || len(m.Data) < 8 {
		return 0, nil
	}
	pgn = pgnAt(m.Data[5:])
	switch m.Data[0] {
	case 0:
		return pgn, nil
	case 1:
		return pgn, fmt.Errorf("the device at address %d does not have parameter group %d", m.Src, pgn)
	case 2:
		return pgn, fmt.Errorf("the device at address %d does not allow access to parameter group %d", m.Src, pgn)
	case 3:
		return pgn, fmt.Errorf("the device at address %d cannot answer for parameter group %d now", m.Src, pgn)
	}
	return pgn, fmt.Errorf("the device at address %d refused parameter group %d (code %d)", m.Src, pgn, m.Data[0])
}
