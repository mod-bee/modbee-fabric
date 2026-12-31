// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package j1939server is the gateway as a device on a J1939 network (northbound): it has an address of its own, sends
// the gateway's tags in parameter groups, as an engine or a controller does, by the map an administrator keeps in core,
// answers when it is asked for a group, reports faults in its diagnostic message (DM1) while their tags are true,
// tells the faults that were (DM2) and clears either when it is asked (DM11, DM3), and writes what others send to tags. A
// value that is not good is sent as "not available"; a group none of whose tags core knows is not sent. A received value
// goes through core's one write path when it changes.
package j1939server

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	canbus "github.com/otfabric/go-canbus"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path.
type Writer interface {
	WriteTag(ctx context.Context, tagID string, value any, client string) error
}

// Status is how the device is doing, as it posts it to core: the shared counts (a value taken, or a group somebody asked
// for, is one request; a value core refused an exception), and its own.
type Status struct {
	northbound.Status
	Bus   string `json:"bus"`
	BusUp bool   `json:"busUp"`
	// Address is the one it has on the network: -1 without one.
	Address  int   `json:"address"`
	Sent     int64 `json:"sent"`
	Received int64 `json:"received"`
	Answered int64 `json:"answered"`
}

// out is a sent group's state: its message now, and which rows have a value in it.
type out struct {
	g    *groupOut
	data []byte
	has  map[*row]bool
	// said: the others heard that there are no faults, and so nothing is repeated.
	said bool
	// due: it changed, and is to be sent at once.
	due chan struct{}
}

// sendAgain is how long after a message that could not be sent it is sent again, when nothing sends it before.
const sendAgain = time.Second

// happened is a fault's history since the device started.
type happened struct {
	active, was bool
	count       uint8 // how often it came: 126 at most
}

// Server is the device, made from the config and the live values it is given.
type Server struct {
	w     Writer
	log   func(format string, a ...any)
	st    *northbound.Stats
	inbox northbound.Inbox[*row]

	sent, received, answered atomic.Int64

	mu      sync.Mutex
	stale   bool
	cfg     *compiled
	version int
	values  map[string]northbound.Value
	faults  map[j1939.Fault]*happened // by what each is (without its count)
	bus     *canbus.Bus
	node    *j1939bus.Node
	busCfg  string
	stop    context.CancelFunc
	outs    map[target]*out
	lastIn  map[*row]any

	open   func(context.Context, canlink.Link) (canbus.Transport, error)
	up     func(canlink.Link) error
	manage func(canlink.Link, string, can.Managed) error
}

// New returns a device that writes through w and logs with logf.
func New(w Writer, logf func(string, ...any)) *Server {
	s := &Server{w: w, log: logf, st: northbound.NewStats(), values: map[string]northbound.Value{}, faults: map[j1939.Fault]*happened{}, manage: can.ManageInterface,
		open: func(ctx context.Context, l canlink.Link) (canbus.Transport, error) {
			return canlink.Open(ctx, l, "classic", false)
		},
		up: func(l canlink.Link) error {
			if l.SocketCAN() {
				return canlink.InterfaceUp(l.Interface)
			}
			return nil
		}}
	s.inbox.Write = s.write
	return s
}

// Run is the device as the agent runs it (modbee-drivers --server j1939), against core's internal API
// (/api/v1/j1939-server/internal).
func Run(ctx context.Context, c *northbound.Core, version string, logf func(string, ...any)) error {
	s := New(c, logf)
	logf("ModBee J1939 device %s starting", version)
	northbound.RunBus(ctx, c, s, func(c Config) int { return len(c.Points) }, func() any { return s.Status() }, logf)
	return nil
}

// Version is the config's version the device serves.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Fail keeps an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Status is what the device reports to core.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Status: s.st.View(), BusUp: s.bus != nil, Address: -1, Sent: s.sent.Load(), Received: s.received.Load(), Answered: s.answered.Load()}
	if s.cfg != nil {
		st.Bus = s.cfg.cfg.Link.Where()
	}
	if s.node != nil {
		if a, err := s.node.Address(); err == nil {
			st.Address = int(a)
		}
	}
	return st
}

func (c *compiled) busKey() string {
	return fmt.Sprintf("%+v/%+v/%+v", c.cfg.Link, c.cfg.Managed, c.cfg.Station)
}

// SetConfig takes a config. A changed bus or station joins the network again; a changed map does not.
func (s *Server) SetConfig(cfg Config) error {
	c, err := cfg.compile()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg, s.version = c, cfg.Version
	again := s.bus != nil && s.busCfg != c.busKey()
	if s.bus != nil && !again {
		s.schedule()
	}
	s.mu.Unlock()
	if !again {
		return nil
	}
	s.log("joining the network again: its settings changed")
	s.Stop()
	return s.Start()
}

// Start opens the bus and joins the network.
func (s *Server) Start() error {
	s.mu.Lock()
	c := s.cfg
	s.mu.Unlock()
	link := c.cfg.Link
	if err := s.manage(link, "classic", c.cfg.Managed); err != nil {
		return err
	}
	if err := s.up(link); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t, err := s.open(ctx, link)
	if err != nil {
		return err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(link.Where()))
	if err != nil {
		_ = t.Close()
		return err
	}
	name, err := c.cfg.Station.Name(j1939.AsDevice)
	var n *j1939bus.Node
	if err == nil {
		n, err = j1939bus.Start(ctx, b, j1939bus.Config{Name: name, Address: c.cfg.Station.Address, OnMessage: s.take, Answer: s.answer})
	}
	if err != nil {
		_ = b.Close()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bus, s.node, s.busCfg = b, n, c.busKey()
	s.schedule()
	return nil
}

// Stop leaves the network.
func (s *Server) Stop() {
	s.mu.Lock()
	b, n := s.bus, s.node
	s.bus, s.node = nil, nil
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.mu.Unlock()
	if b != nil {
		n.Close()
		_ = b.Close()
	}
}

// Up says whether the bus is still there; one that went away is closed (Start opens it again).
func (s *Server) Up() bool {
	s.mu.Lock()
	b, n, c := s.bus, s.node, s.cfg
	s.mu.Unlock()
	if b == nil {
		return false
	}
	failed := false
	select {
	case <-b.Done():
		failed = true
	default:
		failed = b.State() == canbus.StateDown || s.up(c.cfg.Link) != nil
	}
	if failed {
		s.Stop()
		return false
	}
	if _, err := n.Address(); err != nil {
		s.Fail("%v", err)
	}
	if err := can.RecoverBusOff(c.cfg.Link, "classic", c.cfg.Managed); err != nil && c.cfg.Managed.Manage {
		s.Fail("%v", err)
	}
	return true
}

// schedule makes the sent groups again from the map and the values known now, and starts sending them. s.mu is held.
func (s *Server) schedule() {
	if s.stop != nil {
		s.stop()
	}
	var ctx context.Context
	ctx, s.stop = context.WithCancel(context.Background())
	s.outs, s.lastIn = map[target]*out{}, map[*row]any{}
	for t, g := range s.cfg.outs {
		o := &out{g: g, has: map[*row]bool{}, due: make(chan struct{}, 1)}
		s.outs[t] = o
		for _, r := range g.rows {
			s.lay(o, r, s.values[r.pt.TagID])
		}
		go s.tend(ctx, o)
	}
}

// lay puts a tag's value into its group; it says whether the message changed. s.mu is held.
func (s *Server) lay(o *out, r *row, v northbound.Value) bool {
	has := good(v.Q) && v.V != nil
	if r.fault != nil {
		on, _ := drv.Truthy(v.V)
		o.has[r] = has
		h := s.faults[r.fault.Fault]
		if h == nil {
			h = &happened{}
			s.faults[r.fault.Fault] = h
		}
		if !has || on == h.active {
			return false
		}
		h.active = on
		if on {
			h.count = min(h.count+1, 126)
		} else {
			h.was = true
		}
		return true
	}
	var next []byte
	if has {
		var err error
		if next, err = r.place.Lay(o.data, v.V); err != nil {
			has = false
			s.Fail("%s: %v", r.pt.Path, err)
		}
	}
	if !has {
		next = r.place.None(o.data)
	}
	_, o.has[r] = s.values[r.pt.TagID]
	changed := !bytes.Equal(next, o.data)
	o.data = next
	return changed
}

// diagnostic is the lamps that are lit, and the active faults or the ones that were. s.mu is held.
func (s *Server) diagnostic(o *out, active bool) []byte {
	lights := byte(0)
	var list []j1939.Fault
	for _, r := range o.g.rows { // in the map's order
		h := s.faults[r.fault.Fault]
		if h == nil {
			continue
		}
		if h.active {
			lights |= r.fault.lamp
		}
		if f := r.fault.Fault; h.active == active && (active || h.was) {
			f.Count = h.count
			list = append(list, f)
		}
	}
	return j1939.AppendFaults([]byte{lights, 0xFF}, list)
}

// failing: one of the group's faults is active. s.mu is held.
func (s *Server) failing(o *out) bool {
	return slices.ContainsFunc(o.g.rows, func(r *row) bool {
		h := s.faults[r.fault.Fault]
		return h != nil && h.active
	})
}

// forget clears the active faults' counts (one whose tag is still true stays, as one that came once) or the ones that
// were. s.mu is held.
func (s *Server) forget(active bool) {
	for f, h := range s.faults {
		switch {
		case h.active && active:
			h.count = 1
		case h.active:
			h.was = false
		case !active:
			delete(s.faults, f)
		}
	}
}

// message is what the group holds now; false: core knows none of its tags, or is silent. s.mu is held.
func (s *Server) message(o *out) ([]byte, bool) {
	if s.stale {
		return nil, false
	}
	any := false
	for _, has := range o.has {
		any = any || has
	}
	if o.g.pgn != j1939.Faults {
		return bytes.Clone(o.data), any
	}
	return s.diagnostic(o, true), any
}

// SetValues takes core's live values. A group that sends changes goes out when its message changed, and the faults when
// one comes or goes: it is sent beside, as a long message takes seconds and the values that follow do not wait.
func (s *Server) SetValues(vs []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = false
	for _, v := range vs {
		s.values[v.ID] = v
		for _, o := range s.outs {
			for _, r := range o.g.rows {
				if r.pt.TagID == v.ID && s.lay(o, r, v) && (r.pt.Send == sendChange || r.fault != nil) {
					select {
					case o.due <- struct{}{}:
					default: // it is sent with the values of then
					}
				}
			}
		}
	}
}

// SetStale says core's live values stopped: nothing is sent until they come again.
func (s *Server) SetStale() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = true
}

// tend sends a group: when it is due, and each period.
func (s *Server) tend(ctx context.Context, o *out) {
	var period <-chan time.Time
	if o.g.period > 0 {
		t := time.NewTicker(o.g.period)
		defer t.Stop()
		period = t.C
		s.send(ctx, o)
	}
	var again <-chan time.Time
	for {
		sent := true
		select {
		case <-ctx.Done():
			return
		case <-o.due:
			sent = s.send(ctx, o)
		case <-again:
			sent = s.send(ctx, o)
		case <-period:
			s.mu.Lock()
			quiet := o.g.pgn == j1939.Faults && o.said && !s.failing(o)
			s.mu.Unlock()
			if quiet { // a device without faults has nothing to repeat
				continue
			}
			sent = s.send(ctx, o)
		}
		again = nil
		if !sent && period == nil {
			again = time.After(sendAgain)
		}
	}
}

// send sends a group as it is now; false: it could not be sent.
func (s *Server) send(ctx context.Context, o *out) bool {
	s.mu.Lock()
	n := s.node
	select {
	case <-o.due: // what it was due for is in this one
	default:
	}
	data, ok := s.message(o)
	none, stale := o.g.pgn == j1939.Faults && !s.failing(o), s.stale
	s.mu.Unlock()
	if n == nil || !ok || ctx.Err() != nil {
		return !stale // what is owed is sent when core's values are there again
	}
	// A long message to everybody takes 50 ms for each 7 bytes.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := n.Send(ctx, j1939bus.Message{PGN: o.g.pgn, Priority: o.g.priority, Dst: o.g.dst, Data: data}); err != nil {
		if ctx.Err() == nil {
			s.Fail("%s was not sent: %v", o.g, err)
		}
		return false
	}
	s.sent.Add(1)
	s.mu.Lock()
	o.said = none
	s.mu.Unlock()
	return true
}

// answer is a group somebody asked for. The faults that were, and clearing them, are there when the map has faults.
func (s *Server) answer(pgn uint32) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.outs[target{j1939.Faults, j1939bus.Broadcast}]; o != nil && !s.stale {
		var data []byte
		switch pgn {
		case j1939.PreviousFaults:
			data = s.diagnostic(o, false)
		case j1939.ClearPrevious, j1939.ClearActive:
			s.forget(pgn == j1939.ClearActive)
		default:
			o = nil
		}
		if o != nil {
			s.st.Request("bus")
			s.answered.Add(1)
			return data, true
		}
	}
	for t, o := range s.outs {
		if t.pgn != pgn {
			continue
		}
		if data, ok := s.message(o); ok {
			s.st.Request("bus")
			s.answered.Add(1)
			return data, true
		}
	}
	return nil, false
}

// take writes the received rows' values that changed.
func (s *Server) take(m j1939bus.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.node == nil {
		return
	}
	if m.Dst != j1939bus.Broadcast {
		if a, err := s.node.Address(); err != nil || a != m.Dst {
			return // for another
		}
	}
	for _, r := range s.cfg.ins {
		from, one := r.place.Device()
		if r.place.PGN() != m.PGN || one && from != m.Src {
			continue
		}
		v, err := r.place.Take(m.Data)
		if err != nil {
			continue // it has no value now
		}
		if b, ok := v.([]byte); ok && r.pt.DataType == "string" {
			v = string(b)
		}
		s.received.Add(1)
		if last, seen := s.lastIn[r]; seen && fmt.Sprint(last) == fmt.Sprint(v) {
			continue
		}
		s.lastIn[r] = v
		s.st.Request("bus")
		s.inbox.Put(r, v, fmt.Sprintf("address %d", m.Src))
	}
}

func (s *Server) write(ctx context.Context, r *row, v any, from string) {
	if err := s.w.WriteTag(ctx, r.pt.TagID, v, from); err != nil {
		s.st.Exception()
		s.Fail("%s: the write from %s was refused: %v", r.pt.Path, from, err)
		s.mu.Lock()
		delete(s.lastIn, r) // taken again with the next message
		s.mu.Unlock()
	}
}
