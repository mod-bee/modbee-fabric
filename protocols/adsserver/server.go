// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/discovery"
	"github.com/otfabric/go-ads/server"

	"github.com/mod-bee/modbee-fabric/protocols/adsline"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	// writeBudget is the longest a client's write waits for the Writer (each part of it has the Writer's own time).
	writeBudget = 15 * time.Second
	// helloBudget is how soon a new connection has to say who it is.
	helloBudget = 5 * time.Second
	// searchPort is where controllers answer who searches for them.
	searchPort = 48899
)

func good(q int) bool { return q == 192 || q == 2 }

// Status is how the server is doing: as the other servers', its clients with their AMS Net ID, and who was turned away.
type Status struct {
	northbound.Status
	Clients []ClientView `json:"clients"`
	// TurnedAway is the last one that was refused, nil when nobody was.
	TurnedAway *TurnedAway `json:"turnedAway"`
}

// ClientView is a connected client. NetID is "" until it asked for something.
type ClientView struct {
	northbound.ClientView
	NetID string `json:"netId"`
}

// TurnedAway is who was refused: what has to be in Clients to let it in.
type TurnedAway struct {
	At      time.Time `json:"at"`
	Address string    `json:"address"`
	// NetID is "" when it said none.
	NetID string `json:"netId"`
	// Why is for the log.
	Why string `json:"why"`
}

// Server answers ADS from the config and the values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats

	// taking: a client's write holds it shared until it is done, a new config alone, so that a write is always carried out
	// for the variables it was sent to.
	taking sync.RWMutex

	mu       sync.Mutex
	cfg      *compiled
	values   map[string]northbound.Value
	stale    bool
	readable map[*placed]bool
	run      bool
	changes  uint32 // the online changes so far
	srv      *server.Server
	found    *discovery.Responder
	ctx      context.Context
	addr     string

	wmu     sync.Mutex
	writing map[string]*sync.Mutex // by tag: its writes one after the other

	cmu        sync.Mutex
	conns      map[string]net.Conn // by the client's own address
	netIDs     map[uint64]string   // by the connection's number
	remotes    map[uint64]string
	turnedAway *TurnedAway
}

// New is a server writing through w and logging with log (nil: silent).
func New(w Writer, log func(format string, a ...any)) *Server {
	if log == nil {
		log = func(string, ...any) {}
	}
	return &Server{w: w, log: log, st: northbound.NewStats(), values: map[string]northbound.Value{}, stale: true, run: true,
		readable: map[*placed]bool{}, writing: map[string]*sync.Mutex{}, conns: map[string]net.Conn{}, netIDs: map[uint64]string{},
		remotes: map[uint64]string{}}
}

// Version is the version of the config that is served: 0 before the first, and while a started server has no port, so that
// who follows the version gives it the config again.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.ctx != nil && s.srv == nil {
		return 0
	}
	return s.cfg.cfg.Version
}

// SetConfig takes a new config, or refuses it whole with all that is wrong and keeps the one before.
func (s *Server) SetConfig(c Config) error {
	c.Points = slices.Clone(c.Points)
	next, err := compile(c)
	if err != nil {
		return err
	}
	s.taking.Lock()
	defer s.taking.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.cfg
	if s.srv == nil {
		s.cfg = next
		if s.ctx != nil && s.ctx.Err() == nil {
			return s.listen() // the start before failed
		}
		return nil
	}
	if !next.same(before) {
		s.close()
		s.cfg = next
		return s.listen()
	}
	p, readable := s.filled(next)
	s.changes++
	p.Set = append(p.Set, server.Value{Name: changeCount, Data: binary.LittleEndian.AppendUint32(nil, s.changes)})
	if _, err := s.srv.OnlineChange(p); err != nil {
		s.changes--
		return err
	}
	s.cfg, s.readable = next, readable
	return nil
}

// Start listens on addr (":48898") and serves until ctx ends or Stop.
func (s *Server) Start(ctx context.Context, addr string) (net.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return nil, errors.New("no config yet")
	}
	s.ctx, s.addr = ctx, addr
	if err := s.listen(); err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, s.Stop)
	at, err := net.ResolveTCPAddr("tcp", s.addr)
	if err != nil {
		return nil, err
	}
	return at, nil
}

// listen makes the library's server for the config and serves it. mu is held.
func (s *Server) listen() error {
	c := s.cfg
	opts := []server.Option{
		server.WithInfo(adscodec.DeviceInfo{Name: cut(c.cfg.Name, 15), Major: 1}),
		server.WithLimits(server.Limits{Connections: c.cfg.MaxClients}),
		server.WithHandlerTimeout(writeBudget), server.WithFirstFrameTimeout(helloBudget),
		server.WithAuthorizer(s.asked), server.WithEvents(s.event),
	}
	for _, r := range c.clients {
		opts = append(opts, server.WithRoute(r.id, r.ip))
	}
	srv, err := server.New(c.addr, opts...)
	if err != nil {
		return err
	}
	p, readable := s.filled(c)
	p.Set = append(p.Set, server.Value{Name: changeCount, Data: binary.LittleEndian.AppendUint32(nil, s.changes)})
	if _, err := srv.Restart(p); err != nil {
		return err
	}
	srv.HandleWrite(s.written)
	srv.SetState(stateOf(s.run))
	var lc net.ListenConfig
	ln, err := lc.Listen(s.ctx, "tcp", s.addr)
	if err != nil {
		return listenError(s.addr, err)
	}
	s.addr = ln.Addr().String()
	s.srv, s.readable = srv, readable
	if c.cfg.Discoverable {
		s.answerSearches(c)
	}
	in := gate{Listener: adsline.Listen(ln, helloBudget), s: s, known: map[netip.Addr]bool{}, strangers: make(chan struct{}, maxStrangers)}
	for _, r := range c.clients {
		in.known[r.ip] = true
	}
	ctx := s.ctx
	go func() {
		if err := srv.Serve(in); err != nil && !errors.Is(err, server.ErrClosed) && ctx.Err() == nil {
			s.Fail("stopped serving: %v", err)
		}
	}()
	return nil
}

// inUse is Windows' own number for a port that is taken.
const inUse = syscall.Errno(10048)

func listenError(addr string, err error) error {
	var no syscall.Errno
	if errors.As(err, &no) && (no == syscall.EADDRINUSE || no == inUse) {
		_, port, _ := net.SplitHostPort(addr)
		return fmt.Errorf("the port %s is taken on this machine: TwinCAT itself has 48898, so only one of the two can (%w)", port, err)
	}
	return err
}

// answerSearches answers who searches for controllers; the server goes on without it when it cannot. mu is held.
func (s *Server) answerSearches(c *compiled) {
	r, err := discovery.NewResponder(discovery.Info{NetID: c.addr.NetID, Name: cut(c.cfg.Name, 15), Version: discovery.Version{Major: 1}}, nil)
	if err == nil {
		var pc net.PacketConn
		host, _, _ := net.SplitHostPort(s.addr)
		if pc, err = net.ListenPacket("udp4", net.JoinHostPort(v4(host), strconv.Itoa(searchPort))); err == nil {
			s.found = r
			go func() { _ = r.Serve(pc) }()
			return
		}
	}
	s.Fail("searches for controllers on the network are not answered: %v", err)
}

// v4 is a listening address for UDP over IPv4, which searches use.
func v4(host string) string {
	if ip, err := netip.ParseAddr(host); err != nil || ip.Unmap().Is6() {
		return ""
	}
	return host
}

func cut(s string, n int) string {
	out := strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return -1
		}
		return r
	}, s)
	if out == "" {
		out = "ModBee"
	}
	return out[:min(len(out), n)]
}

func stateOf(run bool) adscodec.DeviceState {
	if run {
		return adscodec.DeviceState{ADS: adscodec.StateRun}
	}
	return adscodec.DeviceState{ADS: adscodec.StateStop}
}

// SetState sets what clients read as the PLC's state: Run, or Stop. It is Run until it is called.
func (s *Server) SetState(run bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = run
	if s.srv != nil {
		s.srv.SetState(stateOf(run))
	}
}

// Stop ends every connection and closes the port.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = nil
	s.close()
}

func (s *Server) close() {
	if s.found != nil {
		_ = s.found.Close()
		s.found = nil
	}
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv = nil
	}
}

// Fail records an error (logged when it is a new one).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// ── the values ─────────────────────────────────────────────────────────────────────────────────────────────────────

// SetValues takes values (all of them, or the ones that changed). Every tag's last one is kept, for a config that has the
// tag later.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vals {
		s.values[v.ID] = v
	}
	if s.srv == nil {
		s.stale = false
		return
	}
	if s.stale {
		s.stale = false
		s.show(s.cfg.points)
		return
	}
	var ps []*placed
	for _, v := range vals {
		ps = append(ps, s.cfg.byTag[v.ID]...)
	}
	s.show(ps)
}

// SetStale says that the values stopped: every read is refused until they come again.
func (s *Server) SetStale() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = true
	if s.srv != nil {
		s.show(s.cfg.points)
	}
}

// octets are a point's value as clients read it, or none while it is not good or does not fit. mu is held.
func (s *Server) octets(p *placed) ([]byte, bool) {
	v, ok := s.values[p.TagID]
	if !ok || s.stale || !good(v.Q) || v.V == nil {
		return nil, false
	}
	b, err := p.encode(v.V)
	if err != nil {
		s.Fail("%s: %v", p.who(), err)
		return nil, false
	}
	return b, true
}

// show gives clients the points' values: what is not good is refused before the next read. mu is held.
func (s *Server) show(ps []*placed) {
	var set []server.Value
	var on, off []string
	for _, p := range ps {
		b, ok := s.octets(p)
		if ok {
			set = append(set, server.Value{Name: p.Name, Data: b})
		}
		if ok == s.readable[p] {
			continue
		}
		s.readable[p] = ok
		if ok {
			on = append(on, p.Name)
		} else {
			off = append(off, p.Name)
		}
	}
	err := errors.Join(s.unreadable(adscodec.CodeNotReady, off), s.setAll(set), s.unreadable(adscodec.CodeOK, on))
	if err != nil {
		s.Fail("the values are not shown: %v", err)
	}
}

func (s *Server) unreadable(code adscodec.ReturnCode, names []string) error {
	if len(names) == 0 {
		return nil
	}
	return s.srv.SetUnreadable(code, names...)
}

func (s *Server) setAll(set []server.Value) error {
	if len(set) == 0 {
		return nil
	}
	return s.srv.SetValues(set...)
}

// filled is a config's program with the values held, and which of its points can be read. mu is held.
func (s *Server) filled(c *compiled) (server.Program, map[*placed]bool) {
	p := c.program()
	readable := map[*placed]bool{}
	var on, off []string
	for _, pt := range c.points {
		b, ok := s.octets(pt)
		readable[pt] = ok
		if !ok {
			off = append(off, pt.Name)
			continue
		}
		on = append(on, pt.Name)
		p.Set = append(p.Set, server.Value{Name: pt.Name, Data: b})
	}
	p.Unreadable = []server.Unreadable{{Code: adscodec.CodeOK, Names: on}, {Code: adscodec.CodeNotReady, Names: off}}
	return p, readable
}

// ── a client's write ───────────────────────────────────────────────────────────────────────────────────────────────

// written carries out a client's write before the variable takes it. The library has refused what is not writable.
func (s *Server) written(ctx context.Context, r server.Request, parts []server.WrittenPart) error {
	s.taking.RLock()
	defer s.taking.RUnlock()
	who := fmt.Sprintf("%s, AMS %s", r.Remote.Addr(), r.Source.NetID)
	for _, part := range parts {
		if code := s.writePart(ctx, part, who); code != adscodec.CodeOK {
			s.st.Exception()
			return code
		}
	}
	return nil
}

func (s *Server) writePart(ctx context.Context, part server.WrittenPart, who string) adscodec.ReturnCode {
	s.mu.Lock()
	var p *placed
	if s.cfg != nil {
		p = s.cfg.byName[strings.ToLower(part.Name)]
	}
	s.mu.Unlock()
	if p == nil || !p.Writable {
		return adscodec.CodeInvalidAccess
	}
	// One write of a tag at a time: an element goes into the list as the write before it left it.
	turn := s.turn(p.TagID)
	turn.Lock()
	defer turn.Unlock()
	b, code := s.merged(p, part)
	if code != adscodec.CodeOK {
		s.Fail("%s wrote only a part of %s (%s)", who, p.who(), p.Name)
		return code
	}
	v, err := p.decode(b)
	if err != nil {
		s.Fail("%s wrote to %s what is not a %s: %v", who, p.who(), p.whole, err)
		return adscodec.CodeInvalidData
	}
	back, code, err := s.w.Write(ctx, p.TagID, v, who)
	if code != adscodec.CodeOK {
		s.Fail("refused a write of %v to %s from %s (0x%X): %v", v, p.who(), who, uint32(code), err)
		return code
	}
	held := northbound.Value{ID: p.TagID, V: v, Q: 192, T: time.Now().UnixMilli()}
	if back != nil {
		held = *back
		held.ID = p.TagID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[p.TagID] = held
	if s.srv != nil {
		s.show(s.cfg.byTag[p.TagID])
	}
	s.log("%s wrote %v to %s", who, v, p.who())
	return adscodec.CodeOK
}

func (s *Server) turn(tag string) *sync.Mutex {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	m := s.writing[tag]
	if m == nil {
		m = &sync.Mutex{}
		s.writing[tag] = m
	}
	return m
}

// merged is the whole variable with what a client wrote in it: all of it, a text shorter than its room, elements of an
// array, or one bit.
func (s *Server) merged(p *placed, part server.WrittenPart) ([]byte, adscodec.ReturnCode) {
	at, n := int(part.Offset), len(part.Data)
	if part.Mask == 0 && at == 0 && n == p.bytes() {
		return part.Data, adscodec.CodeOK
	}
	ends := p.text() && at%p.size == 0 && n <= p.size && ended(part.Data, p.Type == "WSTRING")
	switch {
	case part.Mask != 0:
	case ends:
	case !p.array() || at%p.size != 0 || n%p.size != 0 || n == 0:
		return nil, adscodec.CodeInvalidSize
	}
	b := make([]byte, p.bytes())
	if !ends || p.array() { // the rest of it is kept, so it has to be known
		s.mu.Lock()
		cur, ok := s.octets(p)
		s.mu.Unlock()
		if !ok {
			return nil, adscodec.CodeNotReady
		}
		copy(b, cur)
	}
	if part.Mask != 0 {
		b[at] &^= part.Mask
		if part.Data[0] != 0 {
			b[at] |= part.Mask
		}
		return b, adscodec.CodeOK
	}
	copy(b[at:], part.Data)
	return b, adscodec.CodeOK
}

// ended: a text has its end in it.
func ended(b []byte, wide bool) bool {
	if !wide {
		return bytes.IndexByte(b, 0) >= 0
	}
	for i := 0; i+1 < len(b); i += 2 {
		if b[i] == 0 && b[i+1] == 0 {
			return true
		}
	}
	return false
}

// ── the clients ────────────────────────────────────────────────────────────────────────────────────────────────────

// asked counts each request of a client; the library refuses what clients may not do itself.
func (s *Server) asked(_ context.Context, r server.AccessRequest) error {
	s.st.Request(r.Remote.String())
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if s.netIDs[r.ConnID] == "" && r.Source.NetID != (ams.NetID{}) {
		s.netIDs[r.ConnID] = r.Source.NetID.String()
	}
	return nil
}

func (s *Server) event(e server.Event) {
	remote := e.Remote.String()
	switch e.Kind {
	case server.ConnectionAccepted:
		s.cmu.Lock()
		s.remotes[e.ConnID] = remote
		s.cmu.Unlock()
		s.st.SetID(remote, strconv.FormatUint(e.ConnID, 10))
		s.st.Join(remote, remote)
	case server.ConnectionClosed:
		s.cmu.Lock()
		delete(s.remotes, e.ConnID)
		delete(s.netIDs, e.ConnID)
		s.cmu.Unlock()
		s.st.Leave(remote)
		if e.Cause == server.CauseNoRoute {
			s.turnAway(e) // a known address with another Net ID, or the other way round
		}
	case server.ConnectionRefused:
		s.turnAway(e)
	case server.RequestRefused, server.LimitReached:
		s.st.Exception()
	}
}

func (s *Server) turnAway(e server.Event) {
	s.st.Refuse()
	t := &TurnedAway{At: e.Time.UTC(), Address: e.Remote.Addr().Unmap().String(), Why: e.Reason}
	if e.Source.NetID != (ams.NetID{}) {
		t.NetID = e.Source.NetID.String()
	}
	s.cmu.Lock()
	s.turnedAway = t
	s.cmu.Unlock()
	s.Fail("turned away %s, AMS Net ID %s: %s", t.Address, or(t.NetID, "not given"), e.Reason)
}

func or(s, other string) string {
	if s == "" {
		return other
	}
	return s
}

// Status is how the server is doing.
func (s *Server) Status() Status {
	out := Status{Status: s.st.View(), Clients: []ClientView{}}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	for _, c := range out.Status.Clients {
		id, _ := strconv.ParseUint(c.ID, 10, 64)
		out.Clients = append(out.Clients, ClientView{ClientView: c, NetID: s.netIDs[id]})
	}
	out.TurnedAway = s.turnedAway
	return out
}

// Disconnect ends the connection of a client, by its id in the status. It may connect again.
func (s *Server) Disconnect(id string) error {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return northbound.ErrNotFound
	}
	s.cmu.Lock()
	conn := s.conns[s.remotes[n]]
	s.cmu.Unlock()
	if conn == nil {
		return northbound.ErrNotFound
	}
	return conn.Close()
}

// maxStrangers is how many connections of addresses that are not let in may be asked for their name at once.
const maxStrangers = 16

// stranger turns away a connection from an address that nobody let in. It is heard first, since what it asks has its AMS
// Net ID, which somebody needs to let it in.
func (s *Server) stranger(c net.Conn, from netip.Addr) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(helloBudget))
	b := make([]byte, 6+ams.HeaderLen)
	var id ams.NetID
	if _, err := io.ReadFull(c, b); err == nil && b[0] == 0 && b[1] == 0 {
		copy(id[:], b[6+8:])
	}
	s.turnAway(server.Event{Time: time.Now(), Remote: netip.AddrPortFrom(from, 0), Source: ams.Addr{NetID: id}, Reason: "it is not let in"})
}

// gate keeps the connections of the listener, so that one can be ended.
type gate struct {
	net.Listener
	s         *Server
	known     map[netip.Addr]bool
	strangers chan struct{}
}

func (g gate) Accept() (net.Conn, error) {
	var c net.Conn
	var at netip.AddrPort
	for {
		var err error
		if c, err = g.Listener.Accept(); err != nil {
			return nil, err
		}
		at, _ = netip.ParseAddrPort(c.RemoteAddr().String())
		at = netip.AddrPortFrom(at.Addr().Unmap(), at.Port())
		if g.known[at.Addr()] {
			break
		}
		select {
		case g.strangers <- struct{}{}:
			go func() {
				defer func() { <-g.strangers }()
				g.s.stranger(c, at.Addr())
			}()
		default:
			g.s.st.Refuse()
			_ = c.Close()
		}
	}
	key := at.String()
	k := &kept{Conn: c}
	k.gone = sync.OnceFunc(func() {
		g.s.cmu.Lock()
		if g.s.conns[key] == net.Conn(k) {
			delete(g.s.conns, key)
		}
		g.s.cmu.Unlock()
	})
	g.s.cmu.Lock()
	g.s.conns[key] = k
	g.s.cmu.Unlock()
	return k, nil
}

type kept struct {
	net.Conn
	gone func()
}

func (k *kept) Close() error {
	k.gone()
	return k.Conn.Close()
}
