// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package dnp3server is the gateway's northbound DNP3 outstation (otfabric's go-dnp3): gateway tags as DNP3 points by
// core's point map, for a SCADA master, over TCP, TLS (IEC 62351-3, mutual), UDP or a serial line, or connecting out
// to its master; several outstations (link addresses) may share the port. Values come live from core: a change is an
// event in the point's class (deadbands apply) with the time the gateway read it, on the outstation's clock; quality
// is the point's flags. A master's CROB, analog output block or octet string WRITE goes through the gateway's audited
// write path and gets the command status core answers. Polls, events, select-before-operate, freezes, class
// assignment, time synchronization, restarts, device attributes and Secure Authentication v5 are go-dnp3's.
package dnp3server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/server"
)

// Writer is core's one write path: the command status to answer when it refuses (0: written), and why.
type Writer interface {
	// Write writes through core; on success it gives the device's read-back (nil when core gave none).
	Write(ctx context.Context, tagID string, value any, client string) (readBack *northbound.Value, status app.CommandStatus, err error)
}

// redialMax is the longest wait between two attempts to connect to the master: a master back on the network is
// served again within it.
const redialMax = 15 * time.Second

// ErrListen is a config the outstation cannot be served with on this box: its port is taken, its serial port missing.
var ErrListen = errors.New("cannot serve")

type pointKey struct {
	t     server.PointType
	index uint32
}

// served is one point of an outstation's database.
type served struct {
	Point
	typ server.PointType
	st  *station
}

// station is one outstation (link address) and the points it serves.
type station struct {
	addr   int
	srv    *server.Server
	points map[pointKey]*served
}

// endpoint serves the outstations: one Server, or a Group of them on the same connections.
type endpoint interface {
	Serve(l net.Listener) error
	ServeUDP(pc net.PacketConn) error
	ServeConn(rw io.ReadWriteCloser, remote net.Addr) error
	Close() error
}

// Server is the running outstation(s).
type Server struct {
	w     Writer
	logf  func(string, ...any)
	port  int
	stats *stats

	mu       sync.Mutex
	cfg      Config
	key      string
	applied  bool
	stations map[int]*station
	byTag    map[string][]*served
	values   map[string]northbound.Value
	stop     func()
	bound    int // the port listened on (the system's choice for port 0)
}

// New is an outstation with no config yet (it serves nothing until SetConfig).
func New(w Writer, port int, logf func(string, ...any)) *Server {
	return &Server{w: w, logf: logf, port: port, stats: newStats(), stations: map[int]*station{}, byTag: map[string][]*served{},
		values: map[string]northbound.Value{}}
}

// Version is the version of the config served (0 before the first).
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.applied {
		return 0
	}
	return s.cfg.Version
}

// Port is the port the outstation listens on.
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bound
}

// Status is how it is doing, for core.
func (s *Server) Status() Status { return s.stats.view() }

// Fail records an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.stats.fail(msg) {
		s.logf("%s", msg)
	}
}

// SetConfig serves a config: the outstations anew when anything but the points and the Secure Authentication users
// with a role changed, else the points and the users that changed.
func (s *Server) SetConfig(cfg Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applied && cfg.stationKey() == s.key && sameStations(cfg, s.cfg) {
		if err := s.syncUsers(cfg); err != nil {
			return err
		}
		s.syncPoints(cfg)
		s.cfg = cfg
		return nil
	}
	s.applied = false
	s.shutdown()
	if err := s.start(cfg); err != nil {
		s.shutdown()
		return err
	}
	s.cfg, s.key, s.applied = cfg, cfg.stationKey(), true
	return nil
}

// syncUsers provisions the Secure Authentication users with a role that were added or changed on every outstation, and
// removes those that are gone, while masters stay connected. Nothing changes when the new users are not valid.
func (s *Server) syncUsers(cfg Config) error {
	if cfg.SecureAuth == nil {
		return nil
	}
	next, err := cfg.SecureAuth.users()
	if err != nil {
		return err
	}
	was := map[uint16]server.User{}
	if s.cfg.SecureAuth != nil {
		prev, _ := s.cfg.SecureAuth.users()
		for _, u := range prev {
			was[u.Number] = u
		}
	}
	keep := map[uint16]bool{}
	for _, u := range next {
		keep[u.Number] = true
		if p, ok := was[u.Number]; ok && p.Role == u.Role && bytes.Equal(p.UpdateKey, u.UpdateKey) {
			continue
		}
		for _, st := range s.stations {
			if err := st.srv.SetUser(u); err != nil {
				return fmt.Errorf("outstation %d, Secure Authentication user %d: %w", st.addr, u.Number, err)
			}
		}
		s.logf("Secure Authentication user %d set (%s)", u.Number, u.Role)
	}
	for n := range was {
		if keep[n] {
			continue
		}
		for _, st := range s.stations {
			st.srv.RemoveUser(n)
		}
		s.logf("Secure Authentication user %d removed", n)
	}
	return nil
}

func sameStations(a, b Config) bool {
	x, y := a.stations(), b.stations()
	if len(x) != len(y) {
		return false
	}
	have := map[int]bool{}
	for _, n := range y {
		have[n] = true
	}
	for _, n := range x {
		if !have[n] {
			return false
		}
	}
	return true
}

// Close stops serving.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdown()
}

// shutdown closes the outstations and their listeners. The caller holds mu.
func (s *Server) shutdown() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.stations = map[int]*station{}
	s.byTag = map[string][]*served{}
	s.bound = 0
}

// logger passes go-dnp3's warnings and errors to the process's log.
type logger struct{ s *Server }

func (logger) Debugf(string, ...any)            {}
func (logger) Infof(string, ...any)             {}
func (l logger) Warnf(format string, a ...any)  { l.s.logf(format, a...) }
func (l logger) Errorf(format string, a ...any) { l.s.Fail(format, a...) }

// start builds the outstations of cfg, adds their points and serves them. The caller holds mu.
func (s *Server) start(cfg Config) error {
	if cfg.DialMaster != "" && len(cfg.stations()) > 1 {
		return errors.New("an outstation that connects to its master serves one link address")
	}
	var list []*server.Server
	for _, addr := range cfg.stations() {
		st := &station{addr: addr, points: map[pointKey]*served{}}
		opts, err := cfg.options(addr, &handler{s: s, st: st}, s.stats)
		if err != nil {
			return err
		}
		if st.srv, err = server.New(append(opts, server.WithLogger(logger{s}))...); err != nil {
			return fmt.Errorf("outstation %d: %w", addr, err)
		}
		s.stations[addr] = st
		list = append(list, st.srv)
	}
	var ep endpoint
	if len(list) == 1 {
		ep = list[0]
	} else {
		g, err := server.NewGroup(list...)
		if err != nil {
			return err
		}
		ep = g
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	closers := []func(){}
	s.stop = func() {
		cancel()
		_ = ep.Close()
		for _, c := range closers {
			c()
		}
		wg.Wait()
	}
	s.syncPoints(cfg)
	addr := fmt.Sprintf(":%d", s.port)
	switch cfg.Transport {
	case "", "tcp", "tls":
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("%w: port %d: %v", ErrListen, s.port, err)
		}
		s.bound = l.Addr().(*net.TCPAddr).Port
		if cfg.Transport == "tls" {
			tc, err := cfg.tlsConfig(true)
			if err != nil {
				_ = l.Close()
				return err
			}
			l = tls.NewListener(l, tc)
		}
		closers = append(closers, func() { _ = l.Close() })
		wg.Go(func() {
			if err := ep.Serve(l); err != nil && ctx.Err() == nil {
				s.Fail("stopped listening: %v", err)
			}
		})
		if cfg.DialMaster != "" {
			main := list[0]
			wg.Go(func() {
				if err := main.DialAndServe(ctx, cfg.DialMaster, server.Redial{MinDelay: time.Second, MaxDelay: redialMax, Jitter: 0.2}); err != nil && ctx.Err() == nil {
					s.Fail("stopped connecting to the master at %s: %v", cfg.DialMaster, err)
				}
			})
		}
	case "udp":
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return fmt.Errorf("%w: UDP port %d: %v", ErrListen, s.port, err)
		}
		s.bound = pc.LocalAddr().(*net.UDPAddr).Port
		closers = append(closers, func() { _ = pc.Close() })
		wg.Go(func() {
			if err := ep.ServeUDP(pc); err != nil && ctx.Err() == nil {
				s.Fail("stopped serving UDP: %v", err)
			}
		})
	case "serial":
		if cfg.Serial.Port == "" {
			return fmt.Errorf("%w: no serial port is set", ErrListen)
		}
		wg.Go(func() { s.serveSerial(ctx, ep, cfg.Serial) })
	default:
		return fmt.Errorf("transport %q is not tcp, tls, udp or serial", cfg.Transport)
	}
	return nil
}

// serveSerial serves the serial line until ctx ends, opening it again two seconds after it fails.
func (s *Server) serveSerial(ctx context.Context, ep endpoint, line dnp3.SerialLine) {
	for ctx.Err() == nil {
		rw, err := dnp3.OpenSerial(line)
		if err == nil {
			s.stats.OnConnect(serialAddr(line.Port))
			err = ep.ServeConn(rw, serialAddr(line.Port))
			s.stats.OnDisconnect(serialAddr(line.Port), nil)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.Fail("serial line %s: %v", line.Port, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

type serialAddr string

func (serialAddr) Network() string  { return "serial" }
func (a serialAddr) String() string { return string(a) }

// ── points and values ────────────────────────────────────────────────────────────────────────────────────────────

// syncPoints makes each outstation's database what cfg maps: points gone or changed removed, new ones added with the
// tag's value now. The caller holds mu.
func (s *Server) syncPoints(cfg Config) {
	want := map[*station]map[pointKey]Point{}
	for _, st := range s.stations {
		want[st] = map[pointKey]Point{}
	}
	for _, p := range cfg.Points {
		st := s.stations[p.station(cfg.Address)]
		t, ok := pointTypes[p.Type]
		if st == nil || !ok {
			continue
		}
		want[st][pointKey{t, p.Index}] = p
	}
	for st, points := range want {
		for k, had := range st.points {
			if p, keep := points[k]; keep && samePoint(p, had.Point) {
				continue
			}
			s.removePoint(had)
		}
		for k, p := range points {
			if _, has := st.points[k]; has {
				continue
			}
			if err := s.addPoint(st, k, p, cfg.CommandEventClass); err != nil {
				s.Fail("%s as %s %d: %v", p.Path, p.Type, p.Index, err)
			}
		}
	}
}

// samePoint: the same row, its outstation compared by address.
func samePoint(a, b Point) bool {
	sa, sb := a.Station, b.Station
	a.Station, b.Station = nil, nil
	return a == b && (sa == nil) == (sb == nil) && (sa == nil || *sa == *sb)
}

func (s *Server) removePoint(p *served) {
	db := p.st.srv.Database()
	db.Remove(p.typ, p.Index)
	if p.Frozen {
		db.Remove(frozenOf(p.typ), p.Index)
	}
	delete(p.st.points, pointKey{p.typ, p.Index})
	list := s.byTag[p.TagID]
	for i, x := range list {
		if x == p {
			s.byTag[p.TagID] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(s.byTag[p.TagID]) == 0 {
		delete(s.byTag, p.TagID)
	}
}

func frozenOf(t server.PointType) server.PointType {
	if t == server.Counter {
		return server.FrozenCounter
	}
	return server.FrozenAnalogInput
}

func (s *Server) addPoint(st *station, k pointKey, p Point, commandClass int) error {
	pc := server.PointConfig{Class: classOf(p.Class), StaticVariation: uint8(p.StaticVariation), EventVariation: uint8(p.EventVariation), Deadband: p.Deadband}
	if k.t == server.BinaryOutput || k.t == server.AnalogOutput {
		pc.CommandEventClass = classOf(commandClass)
	}
	v, have := s.values[p.TagID]
	db := st.srv.Database()
	if err := db.Add(k.t, k.index, pc, valueOf(k.t, v.V, v.Q, have, 0)); err != nil {
		return err
	}
	if p.Frozen {
		fc := server.PointConfig{Class: pc.Class, EventVariation: uint8(p.EventVariation)}
		var zero app.Value = app.Analog{Flags: app.FlagRestart}
		if k.t == server.Counter {
			fc.StaticVariation = frozenCounterStatic[p.StaticVariation]
			zero = app.Counter{Flags: app.FlagRestart}
		} else {
			fc.StaticVariation = frozenAnalogStatic[p.StaticVariation]
		}
		if err := db.Add(frozenOf(k.t), k.index, fc, zero); err != nil {
			db.Remove(k.t, k.index)
			return fmt.Errorf("its frozen point: %w", err)
		}
	}
	sp := &served{Point: p, typ: k.t, st: st}
	st.points[k] = sp
	s.byTag[p.TagID] = append(s.byTag[p.TagID], sp)
	return nil
}

// SetValues takes live values from core: each mapped point's value, an event when it changed (by its class and
// deadband), the points of one outstation reported together.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	updates := map[*station][]func(*server.Batch) error{}
	for _, v := range vals {
		s.values[v.ID] = v
		for _, p := range s.byTag[v.ID] {
			ts := app.Timestamp(0)
			if v.T > 0 {
				ts = app.TimestampOf(time.UnixMilli(v.T).Add(p.st.srv.Now().Sub(time.Now())))
			}
			val := valueOf(p.typ, v.V, v.Q, true, ts)
			typ, idx := p.typ, p.Index
			updates[p.st] = append(updates[p.st], func(b *server.Batch) error { return b.Update(typ, idx, val, server.EventOnChange) })
		}
	}
	for st, ups := range updates {
		err := st.srv.Database().Batch(func(b *server.Batch) error {
			var first error
			for _, u := range ups {
				if err := u(b); err != nil && first == nil {
					first = err
				}
			}
			return first
		})
		if err != nil {
			s.Fail("a value of outstation %d was not taken: %v", st.addr, err)
		}
	}
}

// LinkUp says whether core's live values are flowing: while they are not, every point keeps its value with
// COMM_LOST (the gateway cannot vouch for it).
func (s *Server) LinkUp(up bool) {
	if up {
		return
	}
	s.mu.Lock()
	lost := make([]northbound.Value, 0, len(s.byTag))
	for id := range s.byTag {
		v := s.values[id]
		v.ID, v.Q = id, qualityNotConnected
		lost = append(lost, v)
	}
	s.mu.Unlock()
	s.SetValues(lost)
}

// point is the served point of an outstation, or nil.
func (s *Server) point(st *station, t server.PointType, index uint32) *served {
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.points[pointKey{t, index}]
}

// describe says what is served, for the log: where, which outstations, how many points.
func (s *Server) describe() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	where := fmt.Sprintf("%s port %d", nonEmpty(s.cfg.Transport, "tcp"), s.bound)
	switch {
	case s.cfg.Transport == "serial":
		where = "serial line " + s.cfg.Serial.Port
	case s.cfg.DialMaster != "":
		where += ", connecting to its master at " + s.cfg.DialMaster
	}
	n := 0
	for _, st := range s.stations {
		n += len(st.points)
	}
	return fmt.Sprintf("%s, outstations %v, %d points", where, s.cfg.stations(), n)
}
