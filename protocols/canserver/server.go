// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package canserver is the gateway's CAN transmitter (northbound): the gateway's tags sent on a CAN bus, in frames laid
// out as the gateway's CAN driver reads the same addresses (a value at a byte of an identifier's frames, a signal of the
// CAN database, an ISO-TP message), by the map an administrator keeps in core; and values the bus sends to the gateway,
// written to tags. A transmitted frame goes out when a tag in it changes, every period, and when a remote frame (RTR)
// asks for it; an ISO-TP message also answers each message that arrives on its link. A frame holding a tag whose value
// is not good (or while core is silent) is not sent, so a receiver's timeout sees the value gone. A received value
// goes through core's one write path when it changes. It is otfabric's go-canbus, on the same links as the CAN driver.
package canserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path.
type Writer interface {
	Write(ctx context.Context, tagID string, value any, client string) error
}

// Status is how the transmitter is doing, as it posts it to core: the shared counts (a frame or message received for a
// row, or a remote frame answered, is one request; a received value core refused an exception), and its own.
type Status struct {
	northbound.Status
	Bus      string `json:"bus"`
	BusUp    bool   `json:"busUp"`
	Sent     int64  `json:"sent"`
	Received int64  `json:"received"`
	Answered int64  `json:"answered"`
	Held     int64  `json:"held"`
}

const writeBudget = 5 * time.Second

// out is a transmitted frame's state: its payload now and which of its rows hold a good value.
type out struct {
	f       *frameOut
	payload []byte
	ok      map[*row]bool
}

func (o *out) good() bool {
	for _, r := range o.f.rows {
		if !o.ok[r] {
			return false
		}
	}
	return true
}

// Server is the transmitter, made from the config and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats

	stale                          atomic.Bool
	sent, received, answered, held atomic.Int64

	mu      sync.Mutex
	cfg     *compiled
	version int
	values  map[string]northbound.Value
	bus     *canbus.Bus
	busCfg  string
	stop    context.CancelFunc
	outs    map[string]*out
	links   map[string]*isotp.Conn
	lastIn  map[*row]any

	// The received values waiting to be written through core, one per row (its newest) in the order they came, and
	// whether a writer is writing them: one at a time, so core never gets a row's older value after its newer.
	qmu     sync.Mutex
	queue   []taken
	queued  map[*row]int
	writing bool

	open   func(context.Context, canlink.Link, string) (canbus.Transport, error)
	up     func(canlink.Link) error
	manage func(canlink.Link, string, can.Managed) error
}

// New returns a transmitter that writes through w and logs with logf.
func New(w Writer, logf func(string, ...any)) *Server {
	return &Server{w: w, log: logf, st: northbound.NewStats(), values: map[string]northbound.Value{},
		open: func(ctx context.Context, l canlink.Link, frames string) (canbus.Transport, error) {
			return canlink.Open(ctx, l, frames, false)
		},
		up:     func(l canlink.Link) error { return upIf(l) },
		manage: can.ManageInterface}
}

func upIf(l canlink.Link) error {
	if l.SocketCAN() {
		return canlink.InterfaceUp(l.Interface)
	}
	return nil
}

// Version is the config's version the transmitter serves.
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

// Status is what the transmitter reports to core.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Status{Status: s.st.View(), BusUp: s.bus != nil, Sent: s.sent.Load(), Received: s.received.Load(), Answered: s.answered.Load(), Held: s.held.Load()}
	if s.cfg != nil {
		out.Bus = s.cfg.cfg.Link.Where()
	}
	return out
}

func (c *compiled) busKey() string {
	return fmt.Sprintf("%+v/%+v/%s", c.cfg.Link, c.cfg.Managed, c.cfg.Frames)
}

// SetConfig takes a config: the schedule, the links and the rows are made again on the open bus; a changed bus opens it
// again.
func (s *Server) SetConfig(cfg Config) error {
	c, err := cfg.compile()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.version = c, cfg.Version
	if s.bus == nil {
		return nil
	}
	if s.busCfg != c.busKey() {
		s.log("opening the bus again: its settings changed")
		s.closeLocked()
		return s.openLocked()
	}
	s.stopLocked()
	return s.startLocked()
}

// Start opens the bus and starts sending and receiving.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openLocked()
}

// Stop closes everything.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

// Up says whether the bus is still there; a failed one is closed (Start opens it again). Its transport reporting it
// down counts (an slcan adapter's stream ended: the bus goes on, backing off, and is never done).
func (s *Server) Up() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bus == nil {
		return false
	}
	failed := false
	select {
	case <-s.bus.Done():
		failed = true
	default:
		failed = s.bus.State() == canbus.StateDown || s.up(s.cfg.cfg.Link) != nil
	}
	if failed {
		s.closeLocked()
		return false
	}
	if s.cfg.cfg.Managed.Manage {
		if err := can.RecoverBusOff(s.cfg.cfg.Link, s.cfg.cfg.Frames, s.cfg.cfg.Managed); err != nil {
			s.Fail("%v", err)
		}
	}
	return true
}

func (s *Server) openLocked() error {
	c := s.cfg.cfg
	if err := s.manage(c.Link, s.cfg.cfg.Frames, c.Managed); err != nil {
		return err
	}
	if err := s.up(c.Link); err != nil {
		return err
	}
	t, err := s.open(context.Background(), c.Link, s.cfg.cfg.Frames)
	if err != nil {
		return err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(c.Link.Where()))
	if err != nil {
		_ = t.Close()
		return err
	}
	s.bus, s.busCfg = b, s.cfg.busKey()
	if err := s.startLocked(); err != nil {
		s.closeLocked()
		return err
	}
	return nil
}

func (s *Server) closeLocked() {
	s.stopLocked()
	if s.bus != nil {
		_ = s.bus.Close()
		s.bus = nil
	}
}

func (s *Server) stopLocked() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	for _, l := range s.links {
		_ = l.Close()
	}
	s.links = nil
}

// startLocked starts the receive loop, each cyclic frame's ticker and each ISO-TP link, with the values known now.
func (s *Server) startLocked() error {
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	c := s.cfg
	opts := []canbus.SubscribeOption{canbus.WithoutEcho(), canbus.WithQueueSize(1024)}
	if c.cfg.Frames == "xl" {
		opts = append(opts, canbus.WithXL())
	}
	sub, err := s.bus.Subscribe(opts...)
	if err != nil {
		return err
	}
	s.outs, s.links, s.lastIn = map[string]*out{}, map[string]*isotp.Conn{}, map[*row]any{}
	links := map[string]can.TPLink{}
	for _, f := range c.outs {
		o := &out{f: f, payload: make([]byte, f.length), ok: map[*row]bool{}}
		s.outs[f.name()] = o
		if f.isLink {
			links[f.name()] = f.link
		}
	}
	for _, r := range c.ins {
		if l, ok := r.srv.Link(); ok {
			links[l.String()] = l
		}
	}
	for name, l := range links {
		conn, err := isotp.Dial(s.bus, l.Config(c.cfg.ISOTPPadding, c.cfg.ISOTPFD, c.cfg.BRS))
		if err != nil {
			cancel()
			_ = sub.Close()
			return fmt.Errorf("the ISO-TP link %s: %w", name, err)
		}
		s.links[name] = conn
		go s.messages(ctx, name, conn)
	}
	for _, o := range s.outs {
		for _, r := range o.f.rows {
			if v, ok := s.values[r.pt.TagID]; ok {
				s.layLocked(o, r, v)
			}
		}
		if o.f.period > 0 {
			go s.cycle(ctx, o)
		}
	}
	go s.receive(ctx, sub)
	return nil
}

// layLocked lays a tag's value into its frame; it says whether the payload changed. mu is held.
func (s *Server) layLocked(o *out, r *row, v northbound.Value) bool {
	if !good(v.Q) || v.V == nil {
		o.ok[r] = false
		return false
	}
	next, err := r.srv.Lay(o.payload, toWire(r, v.V))
	if err != nil {
		o.ok[r] = false
		s.Fail("%s: %v", r.pt.Path, err)
		return false
	}
	if !o.f.isLink && !o.f.frame.XL && s.cfg.cfg.Frames == "classic" && len(next) > 8 {
		o.ok[r] = false
		s.Fail("%s: %d bytes need a CAN FD frame, and the bus's frames are classical", r.pt.Path, len(next))
		return false
	}
	o.ok[r] = true
	changed := !bytes.Equal(next, o.payload)
	o.payload = next
	return changed
}

// SetValues takes core's live values: each transmitted row's frame holds its tag's value, and a frame that sends changes
// goes out when its payload changed.
func (s *Server) SetValues(vs []northbound.Value) {
	s.stale.Store(false)
	s.mu.Lock()
	var send []*out
	for _, v := range vs {
		s.values[v.ID] = v
		if s.cfg == nil {
			continue
		}
		for _, o := range s.outs {
			for _, r := range o.f.rows {
				if r.pt.TagID == v.ID && s.layLocked(o, r, v) && o.f.change && r.pt.Send == sendChange {
					send = append(send, o)
				}
			}
		}
	}
	s.mu.Unlock()
	for _, o := range send {
		s.send(o, false)
	}
}

// SetStale says core's live values stopped: no frame is sent until they come again.
func (s *Server) SetStale() { s.stale.Store(true) }

func (s *Server) cycle(ctx context.Context, o *out) {
	t := time.NewTicker(o.f.period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.send(o, false)
		}
	}
}

// send puts a frame (or an ISO-TP message) of its payload on the bus, unless a value in it is not good.
func (s *Server) send(o *out, answer bool) {
	s.mu.Lock()
	bus, link := s.bus, s.links[o.f.name()]
	payload := append([]byte(nil), o.payload...)
	ok := o.good() && !s.stale.Load()
	s.mu.Unlock()
	if bus == nil {
		return
	}
	if !ok {
		s.held.Add(1)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var err error
	switch {
	case o.f.isLink:
		if link == nil {
			return
		}
		if len(payload) == 0 {
			payload = []byte{0}
		}
		err = link.Send(ctx, payload)
	case o.f.frame.XL:
		if len(payload) == 0 {
			payload = []byte{0}
		}
		x := canbus.XLFrame{Priority: uint16(o.f.frame.ID), VCID: o.f.frame.VCID, Data: payload}
		err = bus.SendXL(ctx, &x)
	default:
		var f canbus.Frame
		fd := o.f.fd || len(payload) > 8
		switch {
		case fd:
			f, err = canbus.NewFD(canbus.ID(o.f.frame.ID), o.f.frame.Ext, o.f.brs, canbus.PadFD(payload, 0))
		case o.f.frame.Ext:
			f, err = canbus.NewExtended(canbus.ID(o.f.frame.ID), payload)
		default:
			f, err = canbus.NewStandard(canbus.ID(o.f.frame.ID), payload)
		}
		if err == nil {
			err = bus.Send(ctx, &f)
		}
	}
	if err != nil {
		s.Fail("%s: not sent: %v", o.f.name(), err)
		return
	}
	s.sent.Add(1)
	if answer {
		s.answered.Add(1)
	}
}

// receive answers remote frames for transmitted frames and takes the values of received rows.
func (s *Server) receive(ctx context.Context, sub *canbus.Subscription) {
	defer sub.Close()
	for {
		var f canbus.Frame
		var x canbus.XLFrame
		isXL, err := sub.ReceiveAny(ctx, &f, &x)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, canbus.ErrClosed) {
				s.Fail("receiving: %v", err)
			}
			return
		}
		var k can.FrameKey
		var data []byte
		if isXL {
			k, data = can.FrameKey{ID: uint32(x.Priority), XL: true, VCID: x.VCID}, x.Data
		} else {
			if f.IsError() {
				continue
			}
			k, data = can.FrameKey{ID: uint32(f.ID), Ext: f.IsExtended()}, f.Payload()
		}
		if !isXL && f.IsRemote() {
			s.mu.Lock()
			o := s.outs[k.String()]
			s.mu.Unlock()
			if o != nil {
				s.st.Request("bus")
				s.send(o, true)
			}
			continue
		}
		s.take(k.String(), data, func(r *row) bool { fk, ok := r.srv.Frame(); return ok && fk == k })
	}
}

// messages answers each message on an ISO-TP link the map transmits on, and takes the values of received rows on it.
func (s *Server) messages(ctx context.Context, name string, conn *isotp.Conn) {
	for {
		msg, err := conn.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, canbus.ErrClosed) {
				return
			}
			continue
		}
		s.mu.Lock()
		o := s.outs[name]
		s.mu.Unlock()
		if o != nil {
			s.st.Request("bus")
			s.send(o, true)
			continue
		}
		s.take(name, msg, func(r *row) bool { l, ok := r.srv.Link(); return ok && l.String() == name })
	}
}

// taken is a received row's value, from the frame or message of name.
type taken struct {
	r    *row
	v    any
	name string
}

// take writes each received row's value that changed through core, in the map's order, after the values received
// before it.
func (s *Server) take(name string, data []byte, match func(*row) bool) {
	s.mu.Lock()
	var rows []*row
	if s.cfg != nil {
		for _, r := range s.cfg.ins {
			if match(r) {
				rows = append(rows, r)
			}
		}
	}
	s.mu.Unlock()
	var changes []taken
	for _, r := range rows {
		s.received.Add(1)
		v, err := r.srv.Take(data)
		if err != nil {
			continue
		}
		v = fromWire(r, v)
		s.mu.Lock()
		last, seen := s.lastIn[r]
		changed := !seen || fmt.Sprint(last) != fmt.Sprint(v)
		if changed {
			s.lastIn[r] = v
		}
		s.mu.Unlock()
		if changed {
			s.st.Request("bus")
			changes = append(changes, taken{r, v, name})
		}
	}
	if len(changes) == 0 {
		return
	}
	s.qmu.Lock()
	if s.queued == nil {
		s.queued = map[*row]int{}
	}
	for _, c := range changes {
		if i, ok := s.queued[c.r]; ok {
			s.queue[i] = c // not written yet: its newest value goes in its place
			continue
		}
		s.queued[c.r] = len(s.queue)
		s.queue = append(s.queue, c)
	}
	start := !s.writing
	s.writing = true
	s.qmu.Unlock()
	if start {
		go s.write()
	}
}

// write writes the queued values through core in their order until none waits.
func (s *Server) write() {
	for {
		s.qmu.Lock()
		batch := s.queue
		s.queue, s.queued = nil, nil
		if len(batch) == 0 {
			s.writing = false
			s.qmu.Unlock()
			return
		}
		s.qmu.Unlock()
		for _, c := range batch {
			ctx, cancel := context.WithTimeout(context.Background(), writeBudget)
			err := s.w.Write(ctx, c.r.pt.TagID, c.v, c.name)
			cancel()
			if err != nil {
				s.st.Exception()
				s.Fail("%s: the write from %s was refused: %v", c.r.pt.Path, c.name, err)
				s.mu.Lock()
				delete(s.lastIn, c.r) // taken again with the next frame
				s.mu.Unlock()
			}
		}
	}
}

// toWire is a tag's value as its row's wire type takes it: a text tag's text as the bytes of a bytes row.
func toWire(r *row, v any) any {
	if t, ok := v.(string); ok && r.pt.WireType == "bytes" {
		return []byte(t)
	}
	return v
}

// fromWire is a row's value as its tag takes it: a bytes row's bytes as a text tag's text.
func fromWire(r *row, v any) any {
	if b, ok := v.([]byte); ok && r.pt.DataType == "string" {
		return string(b)
	}
	return v
}
