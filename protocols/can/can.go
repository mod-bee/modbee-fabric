// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package can is the gateway's driver for a CAN bus, on otfabric's go-canbus. The gateway sits on the bus through a
// Linux CAN interface (SocketCAN: can0, or vcan0 for a virtual bus; its bitrate is the operating system's), or through
// an slcan adapter (a USB-serial CAN adapter, on any operating system) on a serial port or behind a serial server.
// Frames are classical CAN, CAN FD (frames "fd") and CAN XL (frames "xl", SocketCAN only).
//
// A point is a value inside the frames one identifier carries, inside an ISO-TP message, a signal of the connection's
// CAN database, or a value of the bus itself (address.go has the grammar):
//
//	0x123:2       the value starting at byte 2 of frame 0x123, read as the point's wire type
//	0x18FEF100:3  the same in an extended frame (an identifier above 0x7FF, or written with eight digits, is 29-bit)
//	0x123         the frame's whole payload, or a value starting at byte 0
//	xl:0x123:4    a value in the CAN XL frames of priority 0x123
//	isotp:0x7E0/0x7E8  the ISO-TP messages received on 0x7E8 (written: sent on 0x7E0)
//	EngineData.EngineSpeed  a signal, decoded as the database lays it out (scaled, multiplexed, described)
//	bus:state     the controller's state; bus:txErrors, bus:rxErrors, frame and error counters
//
// A number is Intel (little-endian) unless the connection or point says big (Motorola); `count` reads that many in a
// row; a bool is one bit of the byte. Reading answers the last frame with the identifier (stale once older than the
// connection's staleMs, bad until one came); with remoteRequest a read first asks for it with a remote frame. Writing
// sends one frame: the value's bytes over the last frame seen with the identifier (zeros if none), so its other
// values stay; a bytes point writes the payload itself; a signal is laid into its message's last frame.
package can

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/candb"
	"github.com/otfabric/go-canbus/slcan"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "can", Label: "CAN bus", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := tagOf(it, true)
	if err != nil {
		return "", err
	}
	return p.address(), nil
}

// defaultTimeout: how long a read waits for a first frame when the connection sets none.
const defaultTimeout = 5 * time.Second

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
		if db, err = parseDatabase(c.Database); err != nil {
			return nil, err
		}
	}
	timeout := defaultTimeout
	if c.TimeoutMs > 0 {
		timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	if c.ManageInterface && c.SocketCAN() {
		if err := manage(c); err != nil {
			return nil, err
		}
	}
	t, err := canlink.Open(ctx, c.Link, c.Frames, c.ListenOnly)
	if err != nil {
		return nil, err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(c.Where()))
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	// Every frame on the bus and every error frame, but not the gateway's own (a write records what it sent itself).
	opts := []canbus.SubscribeOption{canbus.WithoutEcho(), canbus.WithFilters(canlink.ErrorFrames)}
	if c.Frames == "xl" {
		opts = append(opts, canbus.WithXL())
	}
	sub, err := b.Subscribe(opts...)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	run, stop := context.WithCancel(context.Background())
	cn := &conn{bus: b, sub: sub, up: canlink.Transports.Up, cfg: c, db: db, timeout: timeout, little: c.ByteOrder != "big", run: run, stop: stop,
		last: map[source]frame{}, muxed: map[key]map[uint64]frame{}, watched: map[key]bool{},
		links: map[tpKey]*tpLink{}, sent: map[tpKey]frame{}, arrived: make(chan struct{}),
		listeners: map[int]func(source, frame){}, failed: make(chan error, 1)}
	cn.adapter, _ = t.(*slcan.Conn)
	go cn.receive()
	go cn.watch()
	return cn, nil
}

// frame is the last frame (or ISO-TP message) seen from a source.
type frame struct {
	data []byte
	at   time.Time
	fd   bool
	brs  bool
	// sdt and af: a CAN XL frame's SDU type and acceptance field, kept for writes.
	sdt uint8
	af  uint32
}

type conn struct {
	bus *canbus.Bus
	sub *canbus.Subscription
	// adapter is the slcan adapter (nil on SocketCAN): its state records say the controller's state.
	adapter *slcan.Conn
	up      func(name string) error // a SocketCAN interface is there and up
	cfg     Config
	db      *candb.Database
	timeout time.Duration
	little  bool
	run     context.Context
	stop    context.CancelFunc

	mu sync.Mutex
	// last is each source's newest frame or message: every identifier heard on the bus (up to keptMax of them, and
	// always those a point reads) and every ISO-TP link's.
	last    map[source]frame
	muxed   map[key]map[uint64]frame // a multiplexed message's last frame per value of its switch
	watched map[key]bool
	links   map[tpKey]*tpLink
	sent    map[tpKey]frame // the last message written on each ISO-TP link, and when
	arrived chan struct{}
	// listeners are the subscriptions, told of each frame and message.
	listeners map[int]func(source, frame)
	next      int
	// errorCounters: the transmit and receive error counters of the last error frame that carried them.
	txErrors, rxErrors int

	failed chan error
	once   sync.Once
}

func (c *conn) Close() error {
	c.once.Do(c.stop)
	c.mu.Lock()
	links := c.links
	c.links = map[tpKey]*tpLink{}
	c.mu.Unlock()
	for _, l := range links {
		_ = l.conn.Close()
	}
	_ = c.sub.Close()
	return c.bus.Close()
}

// Failed: the bus went away (the socket or adapter failed, the interface went down), or the connection closed
// (drv.Watcher).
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

// watch fails the connection when the bus ends or its transport reports it down (an slcan adapter's stream ended), or
// a SocketCAN interface goes away or down (a socket on a removed interface is not told). Both are looked at each
// second: the bus tells a state change only to its Metrics, which would queue a copy of every frame received, and the
// kernel does not tell a socket that its interface went down.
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
			if c.cfg.Transport != "socketcan" {
				continue
			}
			_ = recoverBusOff(c.cfg) // a restart refused leaves bus:state saying bus-off
			if err := c.up(c.cfg.Interface); err != nil {
				c.failed <- err
				return
			}
		}
	}
}

// keptMax bounds the identifiers whose frames are kept when no point reads them.
const keptMax = 4096

// receive keeps each identifier's newest frame, and the bus's error counters.
func (c *conn) receive() {
	var f canbus.Frame
	var x canbus.XLFrame
	for {
		isXL, err := c.sub.ReceiveAny(c.run, &f, &x)
		if err != nil {
			return
		}
		var k key
		var fr frame
		switch {
		case isXL:
			k = key{id: uint32(x.Priority), xl: true, vcid: x.VCID}
			fr = frame{data: x.Data, at: received(x.Timestamp), sdt: x.SDT, af: x.AF}
		case f.IsError():
			if info, ok := canbus.ParseError(&f); ok && info.CountersValid {
				c.mu.Lock()
				c.txErrors, c.rxErrors = int(info.TxErrors), int(info.RxErrors)
				c.mu.Unlock()
			}
			continue
		case f.IsRemote():
			continue
		default:
			k = key{id: uint32(f.ID), ext: f.IsExtended()}
			fr = frame{data: slices.Clone(f.Payload()), at: received(f.Timestamp), fd: f.IsFD(), brs: f.Flags&canbus.FlagBRS != 0}
		}
		c.mu.Lock()
		_, known := c.last[source{k: k}]
		keep := known || c.watched[k] || len(c.last) < keptMax
		c.mu.Unlock()
		if keep {
			c.onFrame(source{k: k}, fr)
		}
	}
}

// received is a frame's time: the transport's (the kernel's SO_TIMESTAMPNS, wall-clock time, for SocketCAN), else now
// (slcan gives none).
func received(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// Identity: what the gateway is on.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if err := c.gone(); err != nil {
		return "", err
	}
	frames := map[string]string{"classic": "CAN", "fd": "CAN FD", "xl": "CAN XL"}[c.cfg.Frames]
	switch c.cfg.Transport {
	case "serial":
		return drv.Identified(ctx, drv.Say("{frames} bus through the slcan adapter on {port}", "frames", frames, "port", c.cfg.SerialPort)), nil
	case "tcp":
		return drv.Identified(ctx, drv.Say("{frames} bus through the slcan adapter at {address}", "frames", frames, "address", c.cfg.Address())), nil
	}
	if err := c.up(c.cfg.Interface); err != nil {
		return "", err
	}
	return drv.Identified(ctx, drv.Say("{frames} bus on {interface} (SocketCAN)", "frames", frames, "interface", c.cfg.Interface)), nil
}

// follow keeps the frames with these keys, however many identifiers the bus carries.
func (c *conn) follow(keys []key) {
	c.mu.Lock()
	for _, k := range keys {
		c.watched[k] = true
	}
	c.mu.Unlock()
}

// onFrame records a source's newest frame or message and tells the subscriptions.
func (c *conn) onFrame(s source, f frame) {
	c.mu.Lock()
	c.last[s] = f
	if !s.isTP && c.db != nil && !s.k.xl {
		if m := c.db.Message(canbus.ID(s.k.id), s.k.ext); m != nil {
			if sw := topSwitch(m); sw != nil {
				if v, err := sw.Extract(f.data); err == nil {
					byValue := c.muxed[s.k]
					if byValue == nil {
						byValue = map[uint64]frame{}
						c.muxed[s.k] = byValue
					}
					if _, ok := byValue[v]; ok || len(byValue) < 256 {
						byValue[v] = f
					}
				}
			}
		}
	}
	close(c.arrived)
	c.arrived = make(chan struct{})
	ls := make([]func(source, frame), 0, len(c.listeners))
	for _, l := range c.listeners {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		l(s, f)
	}
}

// await is what find finds, waiting for frames until deadline while it finds nothing.
func (c *conn) await(ctx context.Context, deadline time.Time, find func() (frame, bool)) (frame, bool) {
	for {
		c.mu.Lock()
		f, ok := find()
		arrived := c.arrived
		c.mu.Unlock()
		if ok {
			return f, true
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return frame{}, false
		}
		t := time.NewTimer(wait)
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Stop()
			return frame{}, false
		case <-t.C:
		}
		t.Stop()
	}
}

// frameFor is the frame a point's value is in (called with mu held): the source's last, or for a multiplexed signal
// the newest frame of its message that carries it.
func (c *conn) frameFor(p point, after time.Time) (frame, bool) {
	if p.kind != kindSignal {
		f, ok := c.last[p.src]
		return f, ok && f.at.After(after)
	}
	m, s, err := c.signalOf(p)
	if err != nil {
		return frame{}, false
	}
	if s.Multiplexer == "" {
		f, ok := c.last[p.src]
		return f, ok && f.at.After(after)
	}
	var best frame
	found := false
	for _, f := range c.muxed[messageKey(m)] {
		if f.at.After(after) && active(m, s, f.data) && (!found || f.at.After(best.at)) {
			best, found = f, true
		}
	}
	return best, found
}

// valueOf is a point's value from a frame, stale once the frame is older than staleMs.
func (c *conn) valueOf(it *pb.Item, p point, f frame) *pb.Value {
	var x any
	var err error
	if p.kind == kindSignal {
		var s *candb.Signal
		if _, s, err = c.signalOf(p); err == nil {
			x, err = signalValue(p, s, f.data)
		}
	} else {
		x, err = decode(p, f.data)
	}
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, f.at.UnixMilli())
	}
	v := drv.ToValue(it.GetItemId(), x, f.at.UnixMilli())
	if c.cfg.StaleMs > 0 && time.Since(f.at) > time.Duration(c.cfg.StaleMs)*time.Millisecond {
		v.Quality = drv.QualityStale
	}
	return v
}

// points reads items' addresses; a signal's source is its message's frames, and an ISO-TP link opens.
func (c *conn) points(items []*pb.Item) ([]point, []error) {
	ps := make([]point, len(items))
	errs := make([]error, len(items))
	var keys []key
	for i, it := range items {
		ps[i], errs[i] = tagOf(it, c.little)
		if errs[i] != nil {
			continue
		}
		switch ps[i].kind {
		case kindSignal:
			m, _, err := c.signalOf(ps[i])
			if err != nil {
				errs[i] = err
				continue
			}
			ps[i].src = source{k: messageKey(m)}
			keys = append(keys, ps[i].src.k)
		case kindISOTP:
			errs[i] = c.link(ps[i].src.tp)
		case kindFrame:
			keys = append(keys, ps[i].src.k)
		case kindXL:
			if c.cfg.Frames != "xl" {
				errs[i] = fmt.Errorf("%s is a CAN XL frame, and the connection's frames are %s", ps[i].address(), c.cfg.Frames)
				continue
			}
			keys = append(keys, ps[i].src.k)
		}
	}
	c.follow(keys)
	return ps, errs
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := c.gone(); err != nil {
		return nil, err
	}
	ps, errs := c.points(items)
	// Frames asked for with a remote frame: each answers the request only with a frame sent after it.
	asked := time.Time{}
	if c.cfg.RemoteRequest && !c.cfg.ListenOnly {
		asked = time.Now()
		if err := c.request(ctx, ps, errs); err != nil {
			return nil, err
		}
	}
	// An identifier followed just now has had no time to send: each waits for its first frame, all within one timeout.
	deadline := time.Now().Add(c.timeout)
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		if errs[i] != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		if ps[i].kind == kindBus {
			out[i] = c.busValue(it, ps[i])
			continue
		}
		after := time.Time{}
		switch ps[i].kind {
		case kindFrame, kindSignal:
			after = asked
		case kindISOTP:
			// A message written on the link asks the device: the read waits for its answer, else gives the last one.
			c.mu.Lock()
			written := c.sent[ps[i].src.tp].at
			c.mu.Unlock()
			if f, ok := c.await(ctx, deadline, func() (frame, bool) { return c.frameFor(ps[i], written) }); ok {
				out[i] = c.valueOf(it, ps[i], f)
				continue
			}
		}
		f, ok := c.await(ctx, deadline, func() (frame, bool) { return c.frameFor(ps[i], after) })
		if !ok {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()) // nothing came with it yet
			continue
		}
		out[i] = c.valueOf(it, ps[i], f)
	}
	return out, nil
}

// request sends one remote frame (RTR) for each classical frame the points read, its length the frame's last one
// (or the database's, or 8).
func (c *conn) request(ctx context.Context, ps []point, errs []error) error {
	var keys []key
	for i, p := range ps {
		if errs[i] == nil && (p.kind == kindFrame || p.kind == kindSignal) && !slices.Contains(keys, p.src.k) {
			keys = append(keys, p.src.k)
		}
	}
	for _, k := range keys {
		dlc := classicBytes
		c.mu.Lock()
		if f, ok := c.last[source{k: k}]; ok && len(f.data) <= classicBytes {
			dlc = len(f.data)
		} else if c.db != nil {
			if m := c.db.Message(canbus.ID(k.id), k.ext); m != nil && m.Length <= classicBytes {
				dlc = m.Length
			}
		}
		c.mu.Unlock()
		f, err := canbus.NewRemote(canbus.ID(k.id), k.ext, uint8(dlc))
		if err != nil {
			continue
		}
		if err := c.bus.Send(ctx, &f); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		if c.cfg.ListenOnly {
			st.Error = "the connection only listens to the bus (listenOnly)"
			continue
		}
		if w.GetAlone() { // a frame carries all its values
			err := drv.Shared(it.GetAddress())
			st.Error, st.Cause = err.Error(), drv.CauseOf(err)
			continue
		}
		ps, errs := c.points([]*pb.Item{it})
		p := ps[0]
		if errs[0] != nil {
			st.Error = errs[0].Error()
			continue
		}
		v, err := drv.FromValue(w.GetValue())
		if err != nil {
			st.Error = err.Error()
			continue
		}
		switch p.kind {
		case kindBus:
			err = fmt.Errorf("%s is read, not written", p.address())
		case kindISOTP:
			err = c.writeMessage(ctx, p, v)
		case kindXL:
			err = c.writeXL(ctx, p, v)
		default:
			err = c.writeFrame(ctx, p, v)
		}
		var failed busFailed
		if errors.As(err, &failed) {
			return nil, failed.error
		}
		if err != nil {
			st.Error = err.Error()
			continue
		}
		st.Ok = true
	}
	return out, nil
}

// busFailed is a write's error that is the bus's, not the point's: the host reconnects.
type busFailed struct{ error }

// writeFrame sends a CAN or CAN FD frame with a value laid over its identifier's last frame.
func (c *conn) writeFrame(ctx context.Context, p point, v any) error {
	k := p.src.k
	c.mu.Lock()
	last, seen := c.last[source{k: k}]
	c.mu.Unlock()
	var m *candb.Message
	var payload []byte
	var err error
	if p.kind == kindSignal {
		var s *candb.Signal
		if m, s, err = c.signalOf(p); err != nil {
			return err
		}
		c.mu.Lock()
		if f, ok := c.frameFor(p, time.Time{}); ok {
			last = f
		}
		c.mu.Unlock()
		raw, err := rawOf(s, v)
		if err != nil {
			return err
		}
		if payload, err = setSignal(m, s, last.data, raw); err != nil {
			return err
		}
	} else if payload, err = encode(p, last.data, v, maxFrame); err != nil {
		return err
	}
	// A CAN FD frame where the database says so, where the identifier's last frame is one, or where the payload needs one.
	fd, brs := seen && last.fd, last.brs
	if m != nil {
		fd, brs = m.FD, m.BRS
	} else if !seen || !last.fd {
		brs = c.cfg.BRS
	}
	if len(payload) > classicBytes {
		fd = true
	}
	if fd && c.cfg.Frames == "classic" {
		return fmt.Errorf("%d bytes need a CAN FD frame, and the connection's frames are classical (frames: fd)", len(payload))
	}
	var f canbus.Frame
	if fd {
		payload = canbus.PadFD(payload, 0)
		f, err = canbus.NewFD(canbus.ID(k.id), k.ext, brs, payload)
	} else if k.ext {
		f, err = canbus.NewExtended(canbus.ID(k.id), payload)
	} else {
		f, err = canbus.NewStandard(canbus.ID(k.id), payload)
	}
	if err != nil {
		return err
	}
	if err := c.bus.Send(ctx, &f); err != nil {
		return busFailed{err}
	}
	// The bus's last frame with this identifier is now the one sent (the gateway's own socket does not hear it).
	c.onFrame(source{k: k}, frame{data: payload, at: time.Now(), fd: fd, brs: brs})
	return nil
}

// writeXL sends a CAN XL frame with a value laid over the last one of its priority and VCID (its SDU type and
// acceptance field kept).
func (c *conn) writeXL(ctx context.Context, p point, v any) error {
	s := source{k: p.src.k}
	c.mu.Lock()
	last := c.last[s]
	c.mu.Unlock()
	payload, err := encode(p, last.data, v, maxXL)
	if err != nil {
		return err
	}
	if len(payload) == 0 {
		return fmt.Errorf("a CAN XL frame carries 1 to %d bytes", maxXL)
	}
	x := canbus.XLFrame{Priority: uint16(p.src.k.id), VCID: p.src.k.vcid, SDT: last.sdt, AF: last.af, Data: payload}
	if err := x.Validate(); err != nil {
		return err
	}
	if err := c.bus.SendXL(ctx, &x); err != nil {
		return busFailed{err}
	}
	c.onFrame(s, frame{data: payload, at: time.Now(), sdt: last.sdt, af: last.af})
	return nil
}

// Cyclic: a source's values are reported with the frame or message that brought them, each a report of its own, so
// the host sends them on at once and not gathered for a while (drv.Cyclic).
func (c *conn) Cyclic() bool { return true }

// Subscribe reports these items' values with each frame or message of their sources (what is known now first), and
// once as stale when a source falls silent for longer than staleMs. The bus's values are reported at the period when
// they change; with remoteRequest the frames are asked for at the period.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	ps, errs := c.points(items)
	bySource := map[source][]int{}
	var bus []int
	for i := range items {
		switch {
		case errs[i] != nil:
		case ps[i].kind == kindBus:
			bus = append(bus, i)
		default:
			bySource[ps[i].src] = append(bySource[ps[i].src], i)
		}
	}
	report := func(s source, f frame) []*pb.Value {
		var vals []*pb.Value
		for _, i := range bySource[s] {
			if ps[i].kind == kindSignal {
				if m, sig, err := c.signalOf(ps[i]); err != nil || !active(m, sig, f.data) {
					continue
				}
			}
			vals = append(vals, c.valueOf(items[i], ps[i], f))
		}
		return vals
	}
	c.mu.Lock()
	key := c.next
	c.next++
	c.listeners[key] = func(s source, f frame) {
		if vals := report(s, f); len(vals) > 0 {
			send(vals)
		}
	}
	var now []*pb.Value
	for _, is := range bySource {
		for _, i := range is {
			if f, ok := c.frameFor(ps[i], time.Time{}); ok {
				now = append(now, c.valueOf(items[i], ps[i], f))
			}
		}
	}
	c.mu.Unlock()
	if len(now) > 0 {
		send(now)
	}
	stop := make(chan struct{})
	if c.cfg.StaleMs > 0 {
		go c.staleness(bySource, ps, items, periodMs, stop, send)
	}
	if len(bus) > 0 {
		go c.busReports(items, ps, bus, periodMs, stop, send)
	}
	if c.cfg.RemoteRequest && !c.cfg.ListenOnly {
		go c.requests(ps, errs, periodMs, stop)
	}
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		c.mu.Lock()
		delete(c.listeners, key)
		c.mu.Unlock()
	}, nil
}

// period is a subscription's period, at least 100 ms.
func period(periodMs uint32) time.Duration {
	return max(time.Duration(periodMs)*time.Millisecond, 100*time.Millisecond)
}

// requests asks for a subscription's frames with remote frames at its period.
func (c *conn) requests(ps []point, errs []error, periodMs uint32, stop chan struct{}) {
	t := time.NewTicker(period(periodMs))
	defer t.Stop()
	for {
		if err := c.request(c.run, ps, errs); err != nil {
			return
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

// staleness reports a source's values once as stale when nothing came from it for staleMs.
func (c *conn) staleness(bySource map[source][]int, ps []point, items []*pb.Item, periodMs uint32, stop chan struct{}, send func([]*pb.Value)) {
	t := time.NewTicker(max(time.Duration(periodMs)*time.Millisecond, 250*time.Millisecond))
	defer t.Stop()
	reported := map[int]time.Time{}
	staleAfter := time.Duration(c.cfg.StaleMs) * time.Millisecond
	for {
		select {
		case <-stop:
			return
		case <-c.run.Done():
			return
		case <-t.C:
		}
		var vals []*pb.Value
		c.mu.Lock()
		for _, is := range bySource {
			for _, i := range is {
				f, ok := c.frameFor(ps[i], time.Time{})
				if !ok || time.Since(f.at) <= staleAfter || reported[i].Equal(f.at) {
					continue
				}
				reported[i] = f.at
				vals = append(vals, c.valueOf(items[i], ps[i], f))
			}
		}
		c.mu.Unlock()
		if len(vals) > 0 {
			send(vals)
		}
	}
}
