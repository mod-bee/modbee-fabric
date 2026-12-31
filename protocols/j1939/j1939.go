// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package j1939 is the gateway's driver for SAE J1939, the network of engines, generator sets, trucks and machines on a
// CAN bus. The gateway joins the network with an address of its own, or only listens (protocols/j1939bus), over a CAN
// interface of the operating system or an slcan adapter (protocols/canlink).
//
// A point is a value a device sends (address.go has the grammar). @ and an address on the network says which device; a
// point without one takes the value from whoever sent it last:
//
//	spn:190@0           a parameter by its number in the standard: the engine speed the first engine sends
//	EEC1.EngSpeed@0     a signal of the connection's CAN database, found by its message's group
//	pgn:61444:4@0       a value from byte 4 of a group (bytes are counted from 1), read as the point's wire type
//	pgn:61441:1.5/2@11  the two bits from bit 5 of byte 1
//	pgn:65280@3         all bytes of a group
//	dm1@0               the active faults in words; dm1:count, dm1:spn:110, and the lamps: dm1:stop, dm1:warning…
//	dm2@0               the previously active faults, in the same way
//	clear:active@0      written: the device clears its active faults; clear:previous@0 the previous ones
//	name@0, devices     what a device says it is, and who is on the network
//	bus:state           the controller's state; bus:address the gateway's own address, and the counters
//
// Values are reported as the messages bring them. A group that does not come by itself is asked for. A value the device
// sends as "not available" or "in error" is bad. Writing sends the group to the device named, with the bytes the gateway
// sent last in it, and 0xFF ("no value") where it never sent any.
package j1939

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/candb"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "j1939", Label: "J1939", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := pointOf(it, true)
	if err != nil {
		return "", err
	}
	return p.String(), nil
}

// Station is what the gateway is on a J1939 network.
type Station struct {
	// ListenOnly: it has no address and sends nothing. Values that are only sent when asked for do not come.
	ListenOnly bool `json:"listenOnly"`
	// Address is the one it wants; FixedAddress: it takes no other when a device that goes before it has this one.
	Address      uint8 `json:"address"`
	FixedAddress bool  `json:"fixedAddress"`
	// What its NAME says. IdentityNumber 0: a number made from the machine's name, what it is there as, and its address.
	IdentityNumber uint32 `json:"identityNumber"`
	Manufacturer   uint16 `json:"manufacturer"`
	Function       uint8  `json:"function"`
	FuncInstance   uint8  `json:"functionInstance"`
	ECUInstance    uint8  `json:"ecuInstance"`
	System         uint8  `json:"system"`
	SystemInstance uint8  `json:"systemInstance"`
	IndustryGroup  uint8  `json:"industryGroup"`
}

// What the gateway is on a network as: no two devices may have one NAME, and it can be there as both.
const (
	AsReader = "reader"
	AsDevice = "device"
)

// Name is the station's NAME, as one of these.
func (s Station) Name(as string) (j1939bus.Name, error) {
	n := s.IdentityNumber
	if n == 0 {
		host, _ := os.Hostname()
		h := fnv.New32a()
		_, _ = fmt.Fprintf(h, "%s %s %d", host, as, s.Address)
		n = h.Sum32()%(1<<21-1) + 1
	}
	return j1939bus.Identity{Arbitrary: !s.FixedAddress, IdentityNumber: n, Manufacturer: s.Manufacturer, Function: s.Function, FuncInstance: s.FuncInstance,
		ECUInstance: s.ECUInstance, System: s.System, SystemInstance: s.SystemInstance, IndustryGroup: s.IndustryGroup}.Name()
}

// Check says what is wrong with the station's settings.
func (s Station) Check() error {
	if s.ListenOnly {
		return nil
	}
	if s.Address >= j1939bus.Null {
		return fmt.Errorf("the gateway's address on the network is 0 to 253, not %d", s.Address)
	}
	_, err := s.Name(AsReader)
	return err
}

// Config is a J1939 connection's config bag (edge-contract FIELD_PROTOCOLS 'j1939').
type Config struct {
	canlink.Link
	can.Managed
	Station
	// Database: a CAN database (DBC, KCD or AUTOSAR ARXML) whose messages' signals points name.
	Database string `json:"database"`
	// RequestMs: a group nobody sent for this long is asked for (0: nothing is asked for).
	RequestMs int `json:"requestMs"`
	// StaleMs: a value older than this reads as stale (0: never).
	StaleMs   int    `json:"staleMs"`
	TimeoutMs int    `json:"timeoutMs"`
	ByteOrder string `json:"byteOrder"`
}

func (c *Config) check() error {
	if err := c.Link.Check("classic"); err != nil {
		return err
	}
	if err := c.Station.Check(); err != nil {
		return err
	}
	switch {
	case c.RequestMs < 0:
		return errors.New("requestMs is 0 (nothing is asked for) or more")
	case c.StaleMs < 0:
		return errors.New("staleMs is 0 (never) or more")
	case c.ByteOrder != "" && c.ByteOrder != "little" && c.ByteOrder != "big":
		return fmt.Errorf("byteOrder is little or big, not %q", c.ByteOrder)
	}
	return nil
}

const (
	// defaultTimeout: how long a read waits for a first message, and a write for its answer, when the connection sets none.
	defaultTimeout = 3 * time.Second
	// refusedFor: a device that refused a group is not asked for it again for this long.
	refusedFor = time.Minute
	// keptMax bounds the groups kept that no point reads.
	keptMax = 8192
	// settle is how long a subscription lets the groups come by themselves before it asks for the missing ones.
	settle = 1200 * time.Millisecond
)

// from names what a device sends: a group and its address, or anybody.
type from struct {
	pgn uint32
	at  int
}

// message is the last of its group.
type message struct {
	data []byte
	at   time.Time
	by   uint8
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	var db *candb.Database
	if c.Database != "" {
		var err error
		if db, err = can.Database(c.Database); err != nil {
			return nil, err
		}
	}
	cn := &conn{cfg: c, db: db, timeout: defaultTimeout, up: canlink.Transports.Up, last: map[from]message{}, muxed: map[from]map[uint64]message{}, sent: map[from][]byte{},
		watched: map[from]bool{}, asked: map[from]time.Time{}, written: map[from]time.Time{}, refused: map[from]refusal{}, arrived: make(chan struct{}), listeners: map[int]func(j1939bus.Message){},
		writing: make(chan struct{}, 1), failed: make(chan error, 1)}
	if c.TimeoutMs > 0 {
		cn.timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	if err := cn.join(ctx); err != nil {
		return nil, err
	}
	cn.run, cn.stop = context.WithCancel(context.Background())
	go cn.watch()
	return cn, nil
}

type refusal struct {
	err   error
	first time.Time
	at    time.Time
}

type conn struct {
	place   *place
	bus     *canbus.Bus
	node    *j1939bus.Node
	up      func(name string) error
	cfg     Config
	db      *candb.Database
	timeout time.Duration
	run     context.Context
	stop    context.CancelFunc

	mu sync.Mutex
	// last is each group's newest message, by who sent it and by anybody; muxed the same for each value of a multiplexed
	// message's switch.
	last      map[from]message
	muxed     map[from]map[uint64]message
	sent      map[from][]byte // what the gateway sent last, by whom it was for
	watched   map[from]bool
	asked     map[from]time.Time
	refused   map[from]refusal
	written   map[from]time.Time // when a group was written that its device has not sent since
	arrived   chan struct{}
	listeners map[int]func(j1939bus.Message)
	next      int

	writing chan struct{} // taken while a message is made of what was sent last and a new value, and sent
	failed  chan error
	once    sync.Once
}

func (c *conn) Close() error {
	c.once.Do(func() {
		c.stop()
		c.place.leave(c)
	})
	return nil
}

// Failed: the bus went away or the interface down (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) gone() error {
	select {
	case <-c.bus.Done():
		if err := c.bus.Err(); err != nil {
			return fmt.Errorf("%s went away or down: %w", c.cfg.Where(), err)
		}
		return fmt.Errorf("%s went away or down", c.cfg.Where())
	default:
	}
	return nil
}

// watch fails the connection when the bus ends, or its interface goes away or down, which nothing tells a socket.
func (c *conn) watch() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.run.Done():
			return
		case <-c.bus.Done():
			c.failed <- c.gone()
			return
		case <-t.C:
			if c.bus.State() == canbus.StateDown {
				c.failed <- fmt.Errorf("%s went away or down", c.cfg.Where())
				return
			}
			if !c.cfg.SocketCAN() {
				continue
			}
			_ = can.RecoverBusOff(c.cfg.Link, "classic", c.cfg.Managed) // a restart refused leaves bus:state saying bus-off
			if err := c.up(c.cfg.Interface); err != nil {
				c.failed <- err
				return
			}
		}
	}
}

// Identity: the network, and the address the gateway has on it.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if err := c.gone(); err != nil {
		return "", err
	}
	if c.cfg.ListenOnly {
		return drv.Identified(ctx, drv.Say("J1939 network on {where}, listening", "where", c.where())), nil
	}
	a, err := c.node.Address()
	if err != nil {
		return "", err
	}
	return drv.Identified(ctx, drv.Say("J1939 network on {where}, as address {address}", "where", c.where(), "address", a)), nil
}

func (c *conn) where() string {
	switch c.cfg.Transport {
	case "serial":
		return c.cfg.SerialPort
	case "tcp":
		return c.cfg.Link.Address()
	}
	return c.cfg.Interface
}

// take keeps a message as the newest of its group, and tells who waits for it.
func (c *conn) take(m j1939bus.Message) {
	if pgn, err := j1939bus.Refusal(m); pgn != 0 && err != nil {
		c.mu.Lock()
		k, now := from{pgn, int(m.Src)}, time.Now()
		r := refusal{err: err, first: now, at: now}
		if before, ok := c.refused[k]; ok {
			r.first = before.first
		}
		c.refused[k] = r
		c.mu.Unlock()
	}
	if m.At.IsZero() {
		m.At = time.Now()
	}
	msg := message{data: m.Data, at: m.At, by: m.Src}
	var value uint64
	var sw *candb.Signal
	if d := messageOf(c.db, m.PGN); d != nil {
		if sw = can.Switch(d); sw != nil {
			v, err := sw.Extract(m.Data)
			if err != nil {
				sw = nil
			}
			value = v
		}
	}
	c.mu.Lock()
	for _, k := range []from{{m.PGN, int(m.Src)}, {m.PGN, anybody}} {
		if _, known := c.last[k]; !known && !c.watched[k] && len(c.last) >= keptMax {
			continue
		}
		c.last[k] = msg
		delete(c.refused, k)
		delete(c.written, k)
		if sw != nil {
			if c.muxed[k] == nil {
				c.muxed[k] = map[uint64]message{}
			}
			if _, known := c.muxed[k][value]; known || len(c.muxed[k]) < 256 {
				c.muxed[k][value] = msg
			}
		}
	}
	close(c.arrived)
	c.arrived = make(chan struct{})
	ls := slices.Collect(maps.Values(c.listeners))
	c.mu.Unlock()
	for _, l := range ls {
		l(m)
	}
}

// messageFor is the message a point's value is in: the newest that came, or what the gateway sent there itself. c.mu is held.
func (c *conn) messageFor(p *point) (message, bool) {
	k := from{p.pgn, p.at}
	if p.kind == kindSignal && p.signal.Multiplexer != "" {
		var best message
		for _, m := range c.muxed[k] {
			if can.Active(p.msg, p.signal, m.data) && m.at.After(best.at) {
				best = m
			}
		}
		return best, best.data != nil
	}
	m, ok := c.last[k]
	return m, ok
}

func (c *conn) old(at time.Time) bool {
	return c.cfg.StaleMs > 0 && time.Since(at) > time.Duration(c.cfg.StaleMs)*time.Millisecond
}

func (c *conn) valueOf(it *pb.Item, p *point, m message) *pb.Value {
	x, err := p.take(m.data)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, m.at.UnixMilli())
	}
	v := drv.ToValue(it.GetItemId(), whole(x, it.GetWireType()), m.at.UnixMilli())
	if c.old(m.at) {
		v.Quality = drv.QualityStale
	}
	return v
}

// whole is a whole number, signed when the point is read as a signed one.
func whole(x any, w pb.WireType) any {
	switch w {
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		if n, ok := x.(uint64); ok && n <= math.MaxInt64 {
			return int64(n)
		}
	}
	return x
}

func (c *conn) points(items []*pb.Item) ([]*point, []error) {
	ps, errs := make([]*point, len(items)), make([]error, len(items))
	for i, it := range items {
		if ps[i], errs[i] = pointOf(it, c.cfg.ByteOrder != "big"); errs[i] == nil {
			errs[i] = ps[i].find(c.db)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range ps {
		if errs[i] == nil && p.carried() {
			c.watched[from{p.pgn, p.at}] = true
		}
	}
	return ps, errs
}

// carried: the point's value comes in messages.
func (p *point) carried() bool { return p.kind <= kindFaults }

// missing are the groups of points that have not come for longer than the connection lets them.
func (c *conn) missing(ps []*point, errs []error) []from {
	if c.cfg.ListenOnly || c.cfg.RequestMs == 0 {
		return nil
	}
	every := time.Duration(c.cfg.RequestMs) * time.Millisecond
	now := time.Now()
	var out []from
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range ps {
		if errs[i] != nil || !p.carried() || network(p.pgn) {
			continue
		}
		k := from{p.pgn, p.at}
		if m, ok := c.last[k]; ok && now.Sub(m.at) < every && c.written[k].IsZero() || now.Sub(c.asked[k]) < every || now.Sub(c.refused[k].at) < refusedFor {
			continue
		}
		c.asked[k] = now
		out = append(out, k)
	}
	return out
}

func (c *conn) ask(ctx context.Context, ks []from) {
	for _, k := range ks {
		to := uint8(j1939bus.Broadcast)
		if k.at != anybody {
			to = uint8(k.at)
		}
		_ = c.node.Request(ctx, k.pgn, to) // asked again when it does not come
	}
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	ps, errs := c.points(items)
	began := time.Now()
	c.ask(ctx, c.missing(ps, errs))
	deadline := time.NewTimer(c.timeout)
	defer deadline.Stop()
	out := make([]*pb.Value, len(items))
	waiting := true
	for {
		c.mu.Lock()
		arrived := c.arrived
		open := false
		for i, it := range items {
			switch p := ps[i]; {
			case out[i] != nil:
			case errs[i] != nil:
				out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			case p.carried():
				k := from{p.pgn, p.at}
				if m, ok := c.messageFor(p); ok {
					// What was written is read from the device's next message; when none comes, its last one is what it has.
					if !c.written[k].IsZero() && waiting {
						open = true
						continue
					}
					delete(c.written, k)
					out[i] = c.valueOf(it, p, m)
				} else if b, ok := c.sent[k]; ok {
					out[i] = c.valueOf(it, p, message{data: b, at: time.Now()})
				} else if r := c.refused[k]; waiting && (!r.first.Before(began) || time.Since(r.at) > refusedFor) {
					// A device that refuses to be asked for a group may still send it on its own: the read that asked first
					// waits for that.
					open = true
				} else {
					out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
				}
			}
		}
		c.mu.Unlock()
		if !open {
			break
		}
		select {
		case <-arrived:
		case <-ctx.Done():
			waiting = false
		case <-deadline.C:
			waiting = false
		case <-c.bus.Done():
			return nil, c.gone()
		}
	}
	for i, it := range items {
		if out[i] == nil {
			out[i] = c.own(it, ps[i])
		}
	}
	return out, nil
}

// own is a value the gateway knows itself: who is there, and how the bus is.
func (c *conn) own(it *pb.Item, p *point) *pb.Value {
	now := time.Now().UnixMilli()
	switch p.kind {
	case kindBus:
		if x := c.status(p.what); x != nil {
			return drv.ToValue(it.GetItemId(), whole(x, it.GetWireType()), now)
		}
	case kindClear:
		return drv.ToValue(it.GetItemId(), false, now)
	case kindDevices:
		var words []string
		for _, d := range c.node.Peers() {
			words = append(words, strconv.Itoa(int(d.Address)))
		}
		return drv.ToValue(it.GetItemId(), strings.Join(words, ", "), now)
	case kindName:
		for _, d := range c.node.Peers() {
			if int(d.Address) == p.at && d.Claimed {
				return drv.ToValue(it.GetItemId(), identityText(d.Name), now)
			}
		}
	}
	return drv.Bad(it.GetItemId(), drv.QualityBad, now)
}

func identityText(n j1939bus.Name) string {
	i := n.Identity()
	return fmt.Sprintf("%016X: manufacturer %d, function %d, identity number %d", uint64(n), i.Manufacturer, i.Function, i.IdentityNumber)
}

// status is one of the bus's values: nil when there is none.
func (c *conn) status(name string) any {
	stats := c.bus.Stats()
	switch name {
	case "address":
		if a, err := c.node.Address(); err == nil {
			return uint64(a)
		}
		return nil
	case "txFrames":
		return stats.TxFrames
	case "rxFrames":
		return stats.RxFrames
	case "errorFrames":
		return stats.RxErrors
	case "dropped":
		return stats.Dropped
	}
	state, tx, rx, ok := c.bus.State().String(), 0, 0, false
	if c.cfg.SocketCAN() {
		var s string
		if s, tx, rx, ok = canlink.Controller(c.cfg.Interface); ok {
			state = s
		}
	}
	switch {
	case name == "state":
		return state
	case !ok:
		return nil
	case name == "txErrors":
		return uint64(tx)
	}
	return uint64(rx)
}

// Cyclic: a message's values are reported with it, each message a report of its own (drv.Cyclic).
func (c *conn) Cyclic() bool { return true }

// Subscribe reports values with each message that brings them, what is known first; once as stale when a group falls
// silent; and the gateway's own values at the period, when they change.
func (c *conn) Subscribe(_ context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	ps, errs := c.points(items)
	by := map[from][]int{}
	var own []int
	var now []*pb.Value
	for i, p := range ps {
		switch {
		case errs[i] != nil:
			now = append(now, drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli()))
		case p.carried():
			by[from{p.pgn, p.at}] = append(by[from{p.pgn, p.at}], i)
		default:
			own = append(own, i)
		}
	}
	c.mu.Lock()
	key := c.next
	c.next++
	c.listeners[key] = func(m j1939bus.Message) {
		var vals []*pb.Value
		msg := message{data: m.Data, at: m.At, by: m.Src}
		for _, k := range []from{{m.PGN, int(m.Src)}, {m.PGN, anybody}} {
			for _, i := range by[k] {
				if p := ps[i]; p.kind != kindSignal || can.Active(p.msg, p.signal, m.Data) {
					vals = append(vals, c.valueOf(items[i], p, msg))
				}
			}
		}
		if len(vals) > 0 {
			send(vals)
		}
	}
	for _, is := range by {
		for _, i := range is {
			if m, ok := c.messageFor(ps[i]); ok {
				now = append(now, c.valueOf(items[i], ps[i], m))
			}
		}
	}
	c.mu.Unlock()
	if len(now) > 0 {
		send(now)
	}
	stop := make(chan struct{})
	go c.tend(items, ps, errs, by, own, max(time.Duration(periodMs)*time.Millisecond, 100*time.Millisecond), stop, send)
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		c.mu.Lock()
		delete(c.listeners, key)
		c.mu.Unlock()
	}, nil
}

// tend asks for a subscription's groups that do not come, says when they are stale, and reports the gateway's own values.
func (c *conn) tend(items []*pb.Item, ps []*point, errs []error, by map[from][]int, own []int, period time.Duration, stop chan struct{}, send func([]*pb.Value)) {
	t := time.NewTicker(period)
	defer t.Stop()
	began := time.Now()
	reported := map[int]*pb.Value{}
	stale := map[int]time.Time{}
	silent := map[int]bool{}
	for {
		var vals []*pb.Value
		for _, i := range own {
			if v := c.own(items[i], ps[i]); !drv.SameValue(reported[i], v) {
				reported[i] = v
				vals = append(vals, v)
			}
		}
		c.mu.Lock()
		for _, is := range by {
			for _, i := range is {
				m, ok := c.messageFor(ps[i])
				switch {
				case !ok && !silent[i] && time.Since(began) > max(c.timeout, 2*settle):
					silent[i] = true
					vals = append(vals, drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli()))
				case ok && c.old(m.at) && !stale[i].Equal(m.at):
					stale[i] = m.at
					vals = append(vals, c.valueOf(items[i], ps[i], m))
				}
			}
		}
		c.mu.Unlock()
		if len(vals) > 0 {
			send(vals)
		}
		if time.Since(began) > settle {
			c.ask(c.run, c.missing(ps, errs))
		}
		select {
		case <-stop:
			return
		case <-c.run.Done():
			return
		case <-t.C:
		}
	}
}

// Write sends the groups the values are in: those for one device in one message, laid over what was sent there last.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	select {
	case c.writing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.writing }()
	out := make([]*pb.WriteStatus, len(items))
	type group struct {
		data     []byte
		priority uint8
		items    []int
	}
	groups := map[from]*group{}
	var order []from
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		v, err := drv.FromValue(w.GetValue())
		ps, errs := c.points([]*pb.Item{w.GetItem()})
		p := ps[0]
		switch {
		case err != nil:
		case errs[0] != nil:
			err = errs[0]
		case c.cfg.ListenOnly:
			err = errors.New("the connection only listens to the network")
		case p.kind == kindClear:
			if on, _ := v.(bool); on {
				err = c.clear(ctx, p)
			}
			out[i].Ok = err == nil
		case p.carried() && !j1939bus.ToOne(p.pgn) && p.at != anybody:
			err = fmt.Errorf("group %d goes to everybody, as a value of the gateway: write %s without the device's address", p.pgn, strings.TrimSuffix(p.String(), fmt.Sprintf("@%d", p.at)))
		default:
			k := from{p.pgn, p.at}
			g := groups[k]
			if g == nil {
				c.mu.Lock()
				g = &group{data: c.sent[k], priority: p.priority()}
				c.mu.Unlock()
			}
			var data []byte
			if data, err = p.lay(g.data, v); err == nil {
				g.data = data
				g.items = append(g.items, i)
				if groups[k] == nil {
					groups[k], order = g, append(order, k)
				}
			}
		}
		if err != nil {
			out[i].Error = err.Error()
		}
	}
	for _, k := range order {
		g := groups[k]
		to := uint8(j1939bus.Broadcast)
		if k.at != anybody {
			to = uint8(k.at)
		}
		c.mu.Lock()
		c.written[k] = time.Now() // before it is sent: the device's answer may be quick
		c.mu.Unlock()
		err := c.node.Send(ctx, j1939bus.Message{PGN: k.pgn, Priority: g.priority, Dst: to, Data: g.data})
		if gone := c.gone(); err != nil && gone != nil {
			return nil, gone
		}
		c.mu.Lock()
		if err == nil {
			c.sent[k] = g.data
		} else {
			delete(c.written, k)
		}
		c.mu.Unlock()
		for _, i := range g.items {
			if err != nil {
				out[i].Error = err.Error()
				continue
			}
			out[i].Ok = true
		}
	}
	return out, nil
}

// clear asks a device to clear its faults, and waits for what it answers. Asked of everybody, nobody answers.
func (c *conn) clear(ctx context.Context, p *point) error {
	if p.at == anybody {
		return c.node.Request(ctx, p.pgn, j1939bus.Broadcast)
	}
	answer := make(chan error, 1)
	c.mu.Lock()
	key := c.next
	c.next++
	c.listeners[key] = func(m j1939bus.Message) {
		if pgn, err := j1939bus.Refusal(m); m.PGN == j1939bus.PGNAck && pgn == p.pgn && int(m.Src) == p.at {
			select {
			case answer <- err:
			default:
			}
		}
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.listeners, key)
		c.mu.Unlock()
	}()
	if err := c.node.Request(ctx, p.pgn, uint8(p.at)); err != nil {
		return err
	}
	t := time.NewTimer(c.timeout)
	defer t.Stop()
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return fmt.Errorf("the device at address %d did not answer whether it cleared its faults", p.at)
	}
}
