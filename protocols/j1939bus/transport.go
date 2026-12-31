// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939bus

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	canbus "github.com/otfabric/go-canbus"
)

// The transport protocols: a message of 9 to 1785 bytes is announced and goes in packets of 7, to everybody (BAM) or on a
// connection with its receiver, who says how many packets may come next; the extended protocol does the latter for more.
const (
	ctlRTS, ctlCTS, ctlDone, ctlBAM    = 16, 17, 19, 32
	extRTS, extCTS, extOffset, extDone = 20, 21, 22, 23
	ctlAbort                           = 255

	perPacket   = 7
	maxPlain    = 255 * perPacket
	MaxExtended = 0xFFFFFF * perPacket

	// The times of the standard: between two packets, after a permission, after an announcement, after a pause.
	betweenPackets = 750 * time.Millisecond
	afterAnswer    = 1250 * time.Millisecond
	afterHold      = 1050 * time.Millisecond
	// broadcastGap is the least time between two packets to everybody.
	broadcastGap = 50 * time.Millisecond
	// burst is how many packets the node lets come at once.
	burst = 16
)

const (
	whyBusy     = 1
	whyMemory   = 2
	whyTimeout  = 3
	whySequence = 7
	whySize     = 9
)

// session names a message on its way: one at a time from one node to another, on each protocol.
type session struct {
	src, dst uint8
	ext      bool
}

type incoming struct {
	m      Message
	size   int
	data   []byte
	next   uint32 // the packet expected, from 1
	last   uint32
	offset uint32 // the extended protocol: packets before the block that is coming
	until  uint32 // the last packet allowed
	mine   bool
	most   uint32 // the most packets the sender wants to send at once
	again  int    // how often the same packet was asked for again
	timer  *time.Timer
}

// control is what the receiver of a message says to its sender.
type control struct {
	kind  byte
	count uint32
	next  uint32
	why   byte
}

func (n *Node) control(ext bool, priority, dst, src uint8, mine bool, b []byte, at time.Time) {
	pgn := pgnAt(b[5:])
	k := session{src: src, dst: dst, ext: ext}
	switch kind := b[0]; {
	case !ext && kind == ctlBAM && dst == Broadcast, !ext && kind == ctlRTS && dst != Broadcast, ext && kind == extRTS && dst != Broadcast:
		size, most := int(binary.LittleEndian.Uint16(b[1:])), uint32(b[4])
		if ext {
			size, most = int(binary.LittleEndian.Uint32(b[1:])), 255
		}
		if kind == ctlBAM || most == 0 {
			most = 255
		}
		n.open(k, &incoming{m: Message{PGN: pgn, Priority: priority, Src: src, Dst: dst, At: at}, size: size, next: 1, last: uint32((size + perPacket - 1) / perPacket), mine: mine, most: most})
	case ext && kind == extOffset:
		n.mu.Lock()
		if s := n.in[k]; s != nil && s.m.PGN == pgn {
			s.offset = uint32(b[2]) | uint32(b[3])<<8 | uint32(b[4])<<16
		}
		n.mu.Unlock()
	case kind == ctlAbort:
		n.mu.Lock()
		if s := n.in[k]; s != nil && s.m.PGN == pgn {
			n.end(k, s)
		}
		// The receiver may give up too: then the message goes the other way.
		back := session{src: dst, dst: src, ext: ext}
		if s := n.in[back]; s != nil && !s.mine && s.m.PGN == pgn {
			n.end(back, s)
		}
		n.mu.Unlock()
		if mine {
			n.say(back, control{kind: ctlAbort, why: b[1]})
		}
	case mine && !ext && kind == ctlCTS:
		n.say(session{src: dst, dst: src}, control{kind: ctlCTS, count: uint32(b[1]), next: uint32(b[2])})
	case mine && !ext && kind == ctlDone:
		n.say(session{src: dst, dst: src}, control{kind: ctlDone})
	case mine && ext && kind == extCTS:
		n.say(session{src: dst, dst: src, ext: true}, control{kind: ctlCTS, count: uint32(b[1]), next: pgnAt(b[2:])})
	case mine && ext && kind == extDone:
		n.say(session{src: dst, dst: src, ext: true}, control{kind: ctlDone})
	}
}

// say hands the sender of a message what its receiver said.
func (n *Node) say(k session, c control) {
	n.mu.Lock()
	ch := n.out[k]
	n.mu.Unlock()
	if ch != nil {
		select {
		case ch <- c:
		default: // more than it can use: it is dealing with the last ones
		}
	}
}

// open begins a message that comes in; one that was on its way from the same node is given up.
func (n *Node) open(k session, s *incoming) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if old := n.in[k]; old != nil {
		n.end(k, old)
	}
	if s.size > n.max || s.size < 1 || !k.ext && s.size > maxPlain {
		if s.mine {
			why := byte(whyMemory)
			if !k.ext && s.size > maxPlain || s.size < 1 {
				why = whySize
			}
			n.abort(k, s.m.PGN, why)
		}
		return
	}
	n.in[k] = s
	if s.mine {
		n.permit(k, s)
	}
	s.timer = time.AfterFunc(afterAnswer, func() { n.expire(k, s) })
}

// permit says which packets may come. n.mu is held.
func (n *Node) permit(k session, s *incoming) {
	count := min(burst, s.most, s.last-s.next+1)
	s.until = s.next + count - 1
	b := []byte{ctlCTS, byte(count), byte(s.next), 0xFF, 0xFF, 0, 0, 0}
	if k.ext {
		b[0] = extCTS
		putPGN(b[2:], s.next)
	}
	putPGN(b[5:], s.m.PGN)
	n.tell(k, b)
}

// tell puts a control frame to the sender of a message in the outbox. n.mu is held.
func (n *Node) tell(k session, b []byte) {
	pgn := uint32(PGNTPControl)
	if k.ext {
		pgn = PGNETPControl
	}
	f, err := canbus.NewExtended(canbus.ID(join(7, pgn, k.src, n.address)), b)
	if err != nil {
		return
	}
	select {
	case n.outbox <- f:
	default: // the bus takes nothing: the message ends by its time
	}
}

func (n *Node) abort(k session, pgn uint32, why byte) {
	b := []byte{ctlAbort, why, 0xFF, 0xFF, 0xFF, 0, 0, 0}
	putPGN(b[5:], pgn)
	n.tell(k, b)
}

func (n *Node) expire(k session, s *incoming) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.in[k] != s {
		return
	}
	if s.mine {
		n.abort(k, s.m.PGN, whyTimeout)
	}
	n.end(k, s)
}

// end forgets a message that came in. n.mu is held.
func (n *Node) end(k session, s *incoming) {
	if s.timer != nil {
		s.timer.Stop()
	}
	delete(n.in, k)
}

// data takes a packet of a message in.
func (n *Node) data(ext bool, dst, src uint8, b []byte, at time.Time) {
	k := session{src: src, dst: dst, ext: ext}
	n.mu.Lock()
	s := n.in[k]
	if s == nil || b[0] == 0 {
		n.mu.Unlock()
		return
	}
	packet := s.offset + uint32(b[0])
	switch {
	case packet < s.next: // sent again
		s.timer.Reset(betweenPackets)
		n.mu.Unlock()
		return
	case packet > s.next:
		if s.mine && s.again < 2 {
			// One is missing: let them come again from there, once the rest of the block is through.
			if packet >= s.until {
				s.again++
				n.permit(k, s)
				s.timer.Reset(afterAnswer)
			}
		} else {
			if s.mine {
				n.abort(k, s.m.PGN, whySequence)
			}
			n.end(k, s)
		}
		n.mu.Unlock()
		return
	}
	s.data = append(s.data, b[1:1+min(perPacket, s.size-len(s.data))]...)
	s.next++
	if s.next <= s.last {
		if s.mine && s.next > s.until {
			s.again = 0
			n.permit(k, s)
			s.timer.Reset(afterAnswer)
		} else {
			s.timer.Reset(betweenPackets)
		}
		n.mu.Unlock()
		return
	}
	if s.mine {
		d := []byte{ctlDone, byte(s.size), byte(s.size >> 8), byte(s.last), 0xFF, 0, 0, 0}
		if ext {
			d[0] = extDone
			binary.LittleEndian.PutUint32(d[1:], uint32(s.size))
		}
		putPGN(d[5:], s.m.PGN)
		n.tell(k, d)
	}
	n.end(k, s)
	n.mu.Unlock()
	s.m.Data, s.m.At = s.data, at
	n.deliver(s.m, s.mine)
}

// Send sends a message: up to 8 bytes in a frame, more in packets, which takes 50 ms for each to everybody and as fast
// as the receiver allows to one. Src and At are not looked at.
func (n *Node) Send(ctx context.Context, m Message) error {
	src, err := n.Address()
	if err != nil {
		return err
	}
	if !ToOne(m.PGN) && m.Dst != Broadcast && len(m.Data) <= 8 {
		m.Dst = Broadcast // the number has no room for an address: everybody hears it
	}
	if len(m.Data) <= 8 {
		return n.frame(ctx, m.Priority, m.PGN, m.Dst, src, m.Data)
	}
	if m.Dst == Broadcast && len(m.Data) > maxPlain {
		return fmt.Errorf("a message to everybody holds at most %d bytes, not %d", maxPlain, len(m.Data))
	}
	if len(m.Data) > MaxExtended {
		return fmt.Errorf("a message holds at most %d bytes, not %d", MaxExtended, len(m.Data))
	}
	k := session{src: src, dst: m.Dst, ext: len(m.Data) > maxPlain}
	turn := n.turn(k)
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return ctx.Err()
	case <-n.run.Done():
		return n.gone()
	}
	if m.Dst == Broadcast {
		return n.announce(ctx, src, m)
	}
	return n.connect(ctx, k, m)
}

// turn is held by who sends to a node: one message at a time.
func (n *Node) turn(k session) chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.turns[k] == nil {
		n.turns[k] = make(chan struct{}, 1)
	}
	return n.turns[k]
}

func packets(size int) uint32 { return uint32((size + perPacket - 1) / perPacket) }

// packet is the n-th of a message (from 1), under a number of its own.
func packet(data []byte, i uint32, number byte) []byte {
	b := []byte{number, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	copy(b[1:], data[(i-1)*perPacket:])
	return b
}

func (n *Node) announce(ctx context.Context, src uint8, m Message) error {
	last := packets(len(m.Data))
	b := []byte{ctlBAM, byte(len(m.Data)), byte(len(m.Data) >> 8), byte(last), 0xFF, 0, 0, 0}
	putPGN(b[5:], m.PGN)
	if err := n.frame(ctx, 7, PGNTPControl, Broadcast, src, b); err != nil {
		return err
	}
	for i := uint32(1); i <= last; i++ {
		if err := wait(ctx, broadcastGap); err != nil {
			return err
		}
		if err := n.frame(ctx, 7, PGNTPData, Broadcast, src, packet(m.Data, i, byte(i))); err != nil {
			return err
		}
	}
	return nil
}

// connect sends a message to one node, as many packets at a time as it lets come.
func (n *Node) connect(ctx context.Context, k session, m Message) error {
	said := make(chan control, 8)
	n.mu.Lock()
	n.out[k] = said
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(n.out, k)
		n.mu.Unlock()
	}()
	ctlPGN, dataPGN := uint32(PGNTPControl), uint32(PGNTPData)
	last := packets(len(m.Data))
	b := []byte{ctlRTS, byte(len(m.Data)), byte(len(m.Data) >> 8), byte(last), 0xFF, 0, 0, 0}
	if k.ext {
		ctlPGN, dataPGN = PGNETPControl, PGNETPData
		b[0] = extRTS
		binary.LittleEndian.PutUint32(b[1:], uint32(len(m.Data)))
	}
	putPGN(b[5:], m.PGN)
	giveUp := func(why byte, err error) error {
		b := []byte{ctlAbort, why, 0xFF, 0xFF, 0xFF, 0, 0, 0}
		putPGN(b[5:], m.PGN)
		c, cancel := context.WithTimeout(n.run, sendBudget)
		defer cancel()
		_ = n.frame(c, 7, ctlPGN, k.dst, k.src, b)
		return err
	}
	if err := n.frame(ctx, 7, ctlPGN, k.dst, k.src, b); err != nil {
		return err
	}
	patience := afterAnswer
	for {
		t := time.NewTimer(patience)
		var c control
		select {
		case c = <-said:
			t.Stop()
		case <-t.C:
			return giveUp(whyTimeout, fmt.Errorf("the device at address %d did not take the message (parameter group %d, %d bytes)", k.dst, m.PGN, len(m.Data)))
		case <-ctx.Done():
			t.Stop()
			return giveUp(whyTimeout, ctx.Err())
		case <-n.run.Done():
			t.Stop()
			return n.gone()
		}
		patience = afterAnswer
		switch c.kind {
		case ctlDone:
			return nil
		case ctlAbort:
			return fmt.Errorf("the device at address %d gave the message up (parameter group %d): %w", k.dst, m.PGN, reason(c.why))
		}
		if c.count == 0 { // not now
			patience = afterHold
			continue
		}
		if c.next < 1 || c.next > last {
			return giveUp(whySequence, fmt.Errorf("the device at address %d asked for packet %d of %d", k.dst, c.next, last))
		}
		until := min(last, c.next+c.count-1)
		if k.ext {
			b := []byte{extOffset, byte(until - c.next + 1), 0, 0, 0, 0, 0, 0}
			putPGN(b[2:], c.next-1)
			putPGN(b[5:], m.PGN)
			if err := n.frame(ctx, 7, ctlPGN, k.dst, k.src, b); err != nil {
				return err
			}
		}
		for i := c.next; i <= until; i++ {
			number := byte(i)
			if k.ext {
				number = byte(i - c.next + 1)
			}
			if err := n.frame(ctx, 7, dataPGN, k.dst, k.src, packet(m.Data, i, number)); err != nil {
				return giveUp(whyTimeout, err)
			}
		}
	}
}

func reason(why byte) error {
	switch why {
	case whyBusy:
		return errors.New("it is busy with another one")
	case whyMemory:
		return errors.New("it has no room for it")
	case whyTimeout:
		return errors.New("it waited too long")
	case whySize:
		return errors.New("it is too long")
	}
	return fmt.Errorf("reason %d", why)
}
