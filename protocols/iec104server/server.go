// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec104server is the gateway's IEC 60870-5-104 controlled station (northbound, on otfabric's go-iec60870-5):
// the station of iec60870server (core's point map as information objects, interrogation, spontaneous reports,
// commands through core's one write path, the system commands) on TCP, its events in the library's event queue, one
// per redundancy group, held until acknowledged; a general reset of the process closes every connection. TLS
// (IEC 62351-3) with trust on approval and IEC 62351-5 application-layer security, as the settings say.
package iec104server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/sec"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// WriteResult is core's answer to a controlling station's command (iec60870server's).
type WriteResult = iec60870server.WriteResult

// Core is core's write path, as the server sees it.
type Core = iec60870server.Core

// Server is the controlled station.
type Server struct {
	pki  string
	logf func(string, ...any)
	sta  *iec60870server.Station

	mu      sync.Mutex
	cfg     Config
	station string
	lib     *server.Server
	addr    string
	ln      net.Listener
	st      stats
}

// New is a server that commands through core and keeps its certificates in pki ("" : no TLS, no IEC 62351-5).
func New(core Core, pki string, logf func(string, ...any)) *Server {
	s := &Server{pki: pki, logf: logf, st: newStats()}
	s.sta = iec60870server.NewStation(core, &s.st.Stats, logf)
	return s
}

// Version is the version of the config being served.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig serves a config: its points at once (what a point reported carries over while its tag, address and type
// stay), its station settings by starting the listener again when they changed.
func (s *Server) SetConfig(cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	s.sta.SetRules(cfg.rules())
	if err := s.sta.SetPoints(cfg.Points); err != nil {
		return err
	}
	s.mu.Lock()
	restart := s.lib != nil && cfg.station() != s.station
	s.cfg, s.station = cfg, cfg.station()
	s.mu.Unlock()
	if restart {
		s.logf("the station's settings changed: listening again")
		return s.listen()
	}
	return nil
}

// Start listens on addr ("host:port"); it returns the address it listens on.
func (s *Server) Start(addr string) (net.Addr, error) {
	s.mu.Lock()
	s.addr = addr
	s.mu.Unlock()
	if err := s.listen(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ln.Addr(), nil
}

// listen makes the library's server of the config now (closing the one before) and serves the listener with it.
func (s *Server) listen() error {
	s.mu.Lock()
	cfg, addr, prev := s.cfg, s.addr, s.lib
	s.lib, s.ln = nil, nil
	s.mu.Unlock()
	cas := s.sta.CommonAddrs()
	if prev != nil {
		_ = prev.Close()
	}
	opts := []server.Option{
		server.WithParams(cfg.params()), server.WithASDUParams(cfg.asduParams()), server.WithStateHandler(s.onState),
		server.WithLogger(iec60870.NewSlogLogger(iec60870server.LogHandler(s.logf))),
	}
	if len(cas) > 0 {
		opts = append(opts, server.WithCommonAddrs(cas...))
	}
	if cfg.EventQueue > 0 {
		opts = append(opts, server.WithEventQueue(cfg.EventQueue))
	}
	if cfg.MaxSessions > 0 {
		opts = append(opts, server.WithMaxSessions(cfg.MaxSessions))
	}
	if len(cfg.Allow) > 0 {
		allow := cfg.Allow
		opts = append(opts, server.WithAccept(func(remote net.Addr) bool {
			ap, err := netip.ParseAddrPort(remote.String())
			ok := err == nil && northbound.Allowed(allow, ap.Addr())
			if !ok {
				s.st.Refuse()
				s.logf("refused %s: not an allowed controlling station", remote)
			}
			return ok
		}))
	}
	if len(cfg.RedundancyGroups) > 0 {
		groups := make([]server.RedundancyGroup, len(cfg.RedundancyGroups))
		for i, g := range cfg.RedundancyGroups {
			groups[i] = server.RedundancyGroup{Name: g.Name, Allow: g.Allow}
		}
		opts = append(opts, server.WithRedundancyGroups(groups...))
	}
	var tc *tls.Config
	if cfg.TLS {
		var err error
		var ts *northbound.TrustStore
		if tc, ts, err = tlsConfig(s.pki, s.logf); err != nil {
			s.Fail("%v", err)
			return err
		}
		opts = append(opts, server.WithTLS(tc), server.WithObserver(server.Observer{Connection: func(ev server.ConnectionEvent) {
			if ev.Kind == server.ConnectionRejected && ev.Reason == server.RejectTLSHandshake {
				ts.Refused(ev.Err)
			}
		}}))
	}
	if cfg.Secure.Enabled {
		ca := asdu.CommonAddr(1)
		if len(cas) > 0 {
			ca = cas[0]
		}
		f, err := security(cfg, s.pki, ca, s.onSecurityEvent)
		if err != nil {
			s.Fail("%v", err)
			return err
		}
		opts = append(opts, server.WithSecurity(f))
	}
	lib, err := server.New(s.mux(), opts...)
	if err != nil {
		s.Fail("%v", err)
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = lib.Close()
		return err
	}
	if tc != nil {
		ln = tls.NewListener(ln, tc)
	}
	s.mu.Lock()
	s.lib, s.ln = lib, ln
	s.mu.Unlock()
	s.sta.SetLine(line{s, lib})
	go func() {
		if err := lib.Serve(ln); err != nil && !errors.Is(err, server.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.Fail("stopped serving: %v", err)
		}
	}()
	if s.sta.Primed() {
		s.sta.Initialized(asdu.InitLocalPowerOn)
	}
	return nil
}

// Stop closes the listener and every connection.
func (s *Server) Stop() {
	s.mu.Lock()
	lib := s.lib
	s.lib = nil
	s.mu.Unlock()
	s.sta.SetLine(nil)
	if lib != nil {
		_ = lib.Close()
	}
}

// line is the station's reports as the library's event queues take them.
type line struct {
	s   *Server
	lib *server.Server
}

func (l line) Report(a *asdu.ASDU) error { return l.lib.Enqueue(a) }

func (l line) ClearEvents(p iec60870server.Peer, timeTagged bool) int {
	if ss, ok := p.(peer); ok {
		return l.lib.ClearEvents(ss.Group(), timeTagged)
	}
	return l.lib.ClearEvents("", timeTagged)
}

// Reinitialised closes every connection after the confirmation has gone out: the controlling stations reconnect.
func (l line) Reinitialised() {
	time.AfterFunc(200*time.Millisecond, func() {
		for _, other := range l.lib.Sessions() {
			_ = other.Close()
		}
	})
}

// peer is a session as the station answers it.
type peer struct{ *server.Session }

func (p peer) Send(a *asdu.ASDU) error { return p.Session.Send(p.Context(), a) }

// Where is the controlling station's address and port.
func (p peer) Where() string { return p.RemoteAddr().String() }

// Name is the controlling station's address, as the audit names it.
func (p peer) Name() string {
	client := p.RemoteAddr().String()
	if ap, err := netip.ParseAddrPort(client); err == nil {
		client = ap.Addr().Unmap().String()
	}
	return client
}

// SetValues takes tags' live values (core's first message holds them all: that is the baseline, reported by
// interrogation; each change after it is reported spontaneously, as its point's rules say).
func (s *Server) SetValues(vals []northbound.Value) {
	if s.sta.SetValues(vals) {
		s.sta.Initialized(asdu.InitLocalPowerOn)
	}
}

// SetStale marks every point not topical (core's values stopped coming) and reports the change.
func (s *Server) SetStale() { s.sta.SetStale() }

// Fail notes an error for the status (and the log).
func (s *Server) Fail(format string, a ...any) { s.st.Fail(s.logf, format, a...) }

// Status is what the server reports to core.
func (s *Server) Status() Status {
	s.mu.Lock()
	lib := s.lib
	var groups []string
	if len(s.cfg.RedundancyGroups) == 0 {
		groups = []string{"default"}
	}
	for _, g := range s.cfg.RedundancyGroups {
		groups = append(groups, g.Name)
	}
	s.mu.Unlock()
	st := s.st.status()
	for _, g := range groups {
		q := Queue{Group: g}
		if lib != nil {
			q.Pending, q.Dropped = lib.Pending(g), lib.Dropped(g)
		}
		st.Queues = append(st.Queues, q)
	}
	return st
}

// mux hands every request type the station takes to it.
func (s *Server) mux() *server.Mux {
	m := server.NewMux()
	for _, t := range s.sta.Types() {
		m.HandleFunc(t, func(ss *server.Session, req *asdu.ASDU) { s.sta.Handle(peer{ss}, req) })
	}
	return m
}

// ── sessions and security events ──────────────────────────────────────────────────────────────────────────────────

func (s *Server) onState(ss *server.Session, state iec104.State, err error) {
	switch state {
	case iec104.StateDisconnected:
		s.st.gone(ss.ID())
		s.sta.Expire(ss.ID())
		if err != nil {
			s.logf("%s disconnected: %v", ss.RemoteAddr(), err)
		}
	default:
		peer := ""
		if tc, ok := ss.Conn().(*tls.Conn); ok {
			peer = northbound.PeerName(tc.ConnectionState())
		}
		secure := ""
		if ep := ss.Security(); ep != nil {
			if r := ep.Status().Remote; r != nil {
				secure = r.Subject.CommonName
			}
		}
		s.st.session(ss.ID(), ss.RemoteAddr().String(), ss.Group(), state == iec104.StateStarted, peer, secure)
	}
}

func (s *Server) onSecurityEvent(e sec.Event) {
	if e.Severity == sec.Notice {
		return
	}
	msg := fmt.Sprintf("IEC 62351-5: %s (%d)", e.Mnemonic, e.Count)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	s.Fail("%s", msg)
}
