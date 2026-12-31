// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec101server is the gateway's IEC 60870-5-101 controlled station (northbound, on otfabric's go-iec60870-5):
// the station of iec60870server (core's point map as information objects, interrogation, spontaneous reports and
// cyclic measured values, commands through core's one write path, the system commands and delay acquisition) on a
// serial line — a port of the gateway, a serial server it connects to, or a TCP port a controlling station or its
// serial server connects to — in unbalanced transmission (the controlling station polls class 1 and class 2 data) or
// balanced transmission, with every field size of the standard. The library's authorizer refuses a request the
// station's map has no place for before the station sees it.
package iec101server

import (
	"context"
	"io"
	"sync"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/server"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// Status is what the server reports to core every five seconds.
type Status struct {
	iec60870server.LineStatus
	// Class1 and Class2 are the ASDUs queued for the polls (balanced: Class1 is the send queue).
	Class1 int `json:"class1"`
	Class2 int `json:"class2"`
	iec60870server.Counts
}

// Server is the controlled station.
type Server struct {
	logf func(string, ...any)
	sta  *iec60870server.Station
	st   iec60870server.Stats

	run *iec60870server.Runner

	mu     sync.Mutex
	cfg    Config
	params iec101.Params
	lib    *server.Server
	// held are the reports made while no controlling station is on the line (oldest first, at most QueueSize): the
	// next one gets them once it has reset the link, as a station keeps its events while its line is down.
	held []*asdu.ASDU
}

// New is a server that commands through core.
func New(core iec60870server.Core, logf func(string, ...any)) *Server {
	s := &Server{logf: logf, run: iec60870server.NewRunner()}
	s.sta = iec60870server.NewStation(core, &s.st, logf)
	s.sta.SetLine(holdLine{s})
	return s
}

// Version is the version of the config being served.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig serves a config: its points and rules at once, its line by opening it again when it changed.
func (s *Server) SetConfig(cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	p, _ := cfg.params()
	s.sta.SetRules(cfg.rules(p))
	if err := s.sta.SetPoints(cfg.Points); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg, s.params = cfg, p
	s.mu.Unlock()
	if s.run.Set(cfg.Line, cfg.line()) {
		s.logf("the line's settings changed: opening it again")
	}
	return nil
}

// SetValues takes tags' live values.
func (s *Server) SetValues(vals []northbound.Value) { s.sta.SetValues(vals) }

// SetStale marks every point not topical.
func (s *Server) SetStale() { s.sta.SetStale() }

// Fail notes an error for the status (and the log).
func (s *Server) Fail(format string, a ...any) { s.st.Fail(s.logf, format, a...) }

// Status is what the server reports to core.
func (s *Server) Status() Status {
	st := Status{LineStatus: s.run.Status(), Counts: s.st.Counts()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lib != nil {
		st.Class1, st.Class2 = s.lib.Pending(server.Class1), s.lib.Pending(server.Class2)
	}
	return st
}

// Serve serves the line until ctx ends, opening it again when its settings change; port is the TCP port it listens on
// when the line is one. It returns an error only when it cannot listen.
func (s *Server) Serve(ctx context.Context, port int) error {
	go s.cyclic(ctx)
	return s.run.Run(ctx, port, s.serve, s.Fail)
}

// serve runs the library's station on one connection until it stops.
func (s *Server) serve(rw io.ReadWriteCloser, who string) {
	s.mu.Lock()
	cfg, p := s.cfg, s.params
	s.mu.Unlock()
	ca := asdu.CommonAddr(1)
	if cas := s.sta.CommonAddrs(); len(cas) > 0 {
		ca = cas[0]
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var lib *server.Server
	// The library tells and asks on goroutines of its own, the first time perhaps before New has returned it here.
	ready := make(chan struct{})
	pr := &peer{who: who, ctx: ctx}
	lcfg := server.Config{
		Params: p, LinkAddr: uint16(cfg.LinkAddress), Remote: uint16(cfg.RemoteAddress), CommonAddr: ca, QueueSize: cfg.QueueSize,
		Handler: server.HandlerFunc(func(_ *server.Server, a *asdu.ASDU) { <-ready; s.sta.Handle(pr, a) }),
		OnState: func(st iec101.State, err error) {
			<-ready
			s.run.LinkUp(st == iec101.StateUp)
			if st == iec101.StateUp {
				s.release(lib, cfg.MeasuredClass2)
			}
			if err != nil && st != iec101.StateUp {
				s.logf("the link with %s is %s: %v", who, st, err)
			}
		},
		Authorizer: func(_ context.Context, req server.Request) error {
			if c := s.sta.Refusal(req.ASDU); c != 0 {
				s.st.Request()
				s.st.Refuse()
				return &server.Refusal{Cause: c}
			}
			return nil
		},
		OnRequest: func(e server.RequestEvent) {
			if e.Outcome == server.OutcomeUndecodable || e.Outcome == server.OutcomeProfileRefused {
				s.st.Request()
				s.st.Refuse()
				s.logf("refused a request from %s: %v", who, e.Err)
			}
		},
		Logger: iec60870.NewSlogLogger(iec60870server.LogHandler(s.logf)),
	}
	lib, err := server.New(rw, lcfg)
	if err != nil {
		s.Fail("the station did not start on %s: %v", who, err)
		return
	}
	pr.lib = lib
	close(ready)
	s.mu.Lock()
	s.lib = lib
	s.mu.Unlock()
	s.sta.SetLine(line{lib: lib, class2: cfg.MeasuredClass2})
	<-lib.Done()
	if err := lib.Err(); err != nil {
		s.logf("the station on %s stopped: %v", who, err)
	}
	_ = lib.Close()
	s.sta.SetLine(holdLine{s})
	s.sta.Expire(1)
	s.mu.Lock()
	s.lib = nil
	s.mu.Unlock()
}

// cyclic reports the measured values every CyclicS seconds (cause periodic).
func (s *Server) cyclic(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		every := s.cfg.CyclicS
		s.mu.Unlock()
		if n++; every <= 0 || n < every {
			continue
		}
		n = 0
		s.sta.Cyclic(asdu.CausePeriodic)
	}
}

// holdLine keeps the station's reports while no controlling station is on the line; cyclic values are not kept (the
// next cycle has them).
type holdLine struct{ s *Server }

func (h holdLine) Report(a *asdu.ASDU) error {
	if a.Cause == asdu.CausePeriodic || a.Cause == asdu.CauseBackground {
		return nil
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	h.s.held = append(h.s.held, a)
	if limit := h.s.cfg.QueueSize; limit > 0 && len(h.s.held) > limit {
		h.s.held = h.s.held[len(h.s.held)-limit:]
	} else if limit <= 0 && len(h.s.held) > server.DefaultQueueSize {
		h.s.held = h.s.held[len(h.s.held)-server.DefaultQueueSize:]
	}
	return nil
}

// ClearEvents drops the held reports (the time-tagged ones, for QRP 2).
func (h holdLine) ClearEvents(_ iec60870server.Peer, timeTagged bool) int {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	kept := h.s.held[:0]
	for _, a := range h.s.held {
		if timeTagged && !a.Type.HasTimeTag() {
			kept = append(kept, a)
		}
	}
	n := len(h.s.held) - len(kept)
	h.s.held = kept
	return n
}

func (holdLine) Reinitialised() {}

// release passes the held reports to a station whose link the controlling station has just reset.
func (s *Server) release(lib *server.Server, class2 bool) {
	s.mu.Lock()
	held := s.held
	s.held = nil
	s.mu.Unlock()
	l := line{lib: lib, class2: class2}
	for _, a := range held {
		if err := l.Report(a); err != nil {
			s.Fail("a held event was not queued: %v", err)
		}
	}
}

// line is the station's reports as the library queues them: class 1, or class 2 for cyclic values and (when the
// settings say) spontaneous measured values.
type line struct {
	lib    *server.Server
	class2 bool
}

func (l line) Report(a *asdu.ASDU) error {
	if a.Cause == asdu.CausePeriodic || a.Cause == asdu.CauseBackground || (l.class2 && a.Cause == asdu.CauseSpontaneous && measuredType(a.Type)) {
		return l.lib.SendClass(a, server.Class2)
	}
	return l.lib.Send(a)
}

// ClearEvents: the library's queues hold the events and cannot be cleared one by one.
func (line) ClearEvents(iec60870server.Peer, bool) int { return -1 }

func (line) Reinitialised() {}

func measuredType(t asdu.TypeID) bool {
	switch t {
	case asdu.M_ME_NA_1, asdu.M_ME_NB_1, asdu.M_ME_NC_1, asdu.M_ME_TA_1, asdu.M_ME_TB_1, asdu.M_ME_TC_1,
		asdu.M_ME_TD_1, asdu.M_ME_TE_1, asdu.M_ME_TF_1, asdu.M_ME_ND_1:
		return true
	}
	return false
}

// peer is the controlling station on the line, as the station answers it.
type peer struct {
	lib *server.Server
	who string
	ctx context.Context
}

func (p *peer) Confirm(req *asdu.ASDU) error                     { return p.lib.Confirm(req) }
func (p *peer) Negative(req *asdu.ASDU) error                    { return p.lib.Negative(req) }
func (p *peer) Reject(req *asdu.ASDU, c asdu.Cause) error        { return p.lib.Reject(req, c) }
func (p *peer) Reply(req *asdu.ASDU, c asdu.Cause, n bool) error { return p.lib.Reply(req, c, n) }
func (p *peer) Terminate(req *asdu.ASDU) error                   { return p.lib.Terminate(req) }
func (p *peer) Send(a *asdu.ASDU) error                          { return p.lib.Send(a) }
func (p *peer) ID() uint64                                       { return 1 }
func (p *peer) Where() string                                    { return p.who }
func (p *peer) Name() string                                     { return p.who }
func (p *peer) Context() context.Context                         { return p.ctx }
