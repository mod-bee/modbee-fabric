// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec103server is the gateway as IEC 60870-5-103 protection equipment (northbound, on otfabric's
// go-iec60870-5): indications as time-tagged messages (ASDU 1) on change and to a general interrogation, measurands
// as sets (ASDU 3 and 9) sent cyclically as class 2 data, generic data entries (ASDU 21 and 10) read and written, a
// general command (ASDU 20) switching a writable indication through core's one write path, and the gateway's
// disturbance recorder for the transfer of disturbance data. Time synchronisation and the identification are the
// library's; the library's authorizer refuses a command the map has no writable indication for.
package iec103server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/server"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// Status is what the server reports to core every five seconds.
type Status struct {
	iec60870server.LineStatus
	Class1 int `json:"class1"`
	Class2 int `json:"class2"`
	// Disturbances are the records the recorder holds.
	Disturbances int `json:"disturbances"`
	iec60870server.Counts
}

type value struct {
	v any
	q int
}

func (v value) good() bool { return v.q == drv.QualityGood || v.q == 2 }

// number is a value as a number (a bool 0 or 1); ok is false for none.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x)
	case float32:
		return float64(x), true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// dpi is an indication's tag value as a double point: a bool ON or OFF, an int its number (1 OFF, 2 ON).
func dpi(p Point, v value) iec103.DPI {
	n, ok := number(v.v)
	if !ok {
		return 0
	}
	if p.DataType == "bool" {
		if n != 0 {
			return iec103.DPIOn
		}
		return iec103.DPIOff
	}
	if n >= 0 && n <= 3 {
		return iec103.DPI(n)
	}
	return 0
}

// held is a change of an indication kept for the next controlling system.
type held struct {
	fun, inf int
	dpi      iec103.DPI
	at       time.Time
}

const heldMax = 1024

// Server is the protection equipment.
type Server struct {
	core iec60870server.Core
	logf func(string, ...any)
	st   iec60870server.Stats
	run  *iec60870server.Runner
	rec  *recorder

	mu     sync.Mutex
	cfg    Config
	lib    *server.Server
	values map[string]value
	sent   map[string]iec103.DPI // an indication's last reported state, by "fun/inf"
	// held are the changes made while no controlling system is on the line (oldest first, at most heldMax): the next
	// one gets them once it has reset the link, as protection equipment keeps its events while its line is down.
	held   []held
	primed bool
	stale  bool
}

// New is a server that commands through core.
func New(core iec60870server.Core, logf func(string, ...any)) *Server {
	s := &Server{core: core, logf: logf, run: iec60870server.NewRunner(), values: map[string]value{}, sent: map[string]iec103.DPI{}}
	s.rec = newRecorder(s)
	return s
}

// Version is the version of the config being served.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig serves a config: its map and recorder at once, its line by opening it again when it changed.
func (s *Server) SetConfig(cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	s.rec.configure(cfg)
	if s.run.Set(cfg.Line, cfg.line()) {
		s.logf("the line's settings changed: opening it again")
	}
	return nil
}

func indicationKey(p Point) string { return fmt.Sprintf("%d/%d", p.Fun, p.Inf) }

// SetValues takes tags' live values: an indication whose state changed is reported spontaneously (core's first
// values are the baseline, answered to the general interrogation).
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	first := !s.primed
	s.primed, s.stale = true, false
	type ev struct {
		fun, inf int
		d        iec103.DPI
		at       time.Time // the change's time as core has it (when its value was read), else now
	}
	var events []ev
	for _, nv := range vals {
		v := value{v: nv.V, q: nv.Q}
		s.values[nv.ID] = v
		for _, p := range s.cfg.Points {
			if p.TagID != nv.ID || p.Kind != KindIndication {
				continue
			}
			d := dpi(p, v)
			k := indicationKey(p)
			if last, ok := s.sent[k]; (!ok || last != d) && d != 0 && v.good() {
				s.sent[k] = d
				if ok && !first {
					at := time.Now()
					if nv.T > 0 {
						at = time.UnixMilli(nv.T)
					}
					events = append(events, ev{p.Fun, p.Inf, d, at})
				}
			}
		}
	}
	lib := s.lib
	if lib == nil {
		for _, e := range events {
			s.held = append(s.held, held{e.fun, e.inf, e.d, e.at})
		}
		if over := len(s.held) - heldMax; over > 0 {
			s.held = s.held[over:]
		}
	}
	s.mu.Unlock()
	s.rec.values(vals)
	if lib == nil {
		return
	}
	for _, e := range events {
		if err := lib.Send(timeTagged(lib, e.fun, e.inf, e.d, e.at), server.Class1); err != nil {
			s.Fail("an event was not queued: %v", err)
		}
	}
}

// SetStale: core's values stopped coming; the measurands are sent with their error flag set.
func (s *Server) SetStale() {
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
}

// Fail notes an error for the status (and the log).
func (s *Server) Fail(format string, a ...any) { s.st.Fail(s.logf, format, a...) }

// Status is what the server reports to core.
func (s *Server) Status() Status {
	st := Status{LineStatus: s.run.Status(), Counts: s.st.Counts(), Disturbances: len(s.rec.List())}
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
	go s.measurands(ctx)
	go s.rec.run(ctx)
	return s.run.Run(ctx, port, s.serve, s.Fail)
}

// serve runs the library's equipment on one connection until it stops.
func (s *Server) serve(rw io.ReadWriteCloser, who string) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	var sw [4]byte
	copy(sw[:], cfg.Software)
	col := cfg.Compatibility
	if col == 0 {
		col = 3
	}
	// The library says that the link is up on a goroutine of its own, perhaps before New has returned it here.
	ready := make(chan struct{})
	lcfg := server.Config{
		Link: cfg.Timing.Link(), LinkAddr: uint8(cfg.LinkAddress), CommonAddr: uint8(cfg.CommonAddress), Fun: iec103.FunctionType(cfg.FunctionType),
		Identification: iec103.IdentificationOf(uint8(col), cfg.Manufacturer, sw), Handler: server.HandlerFunc(s.handle),
		SyncTimeout: time.Duration(cfg.SyncTimeoutH) * time.Hour, AnswerBroadcastSync: cfg.AnswerBroadcastSync, PaceChannels: true,
		OnTimeSync: func(t time.Time, broadcast bool) {
			by := who
			if broadcast {
				by += " (broadcast)"
			}
			s.st.Request()
			s.st.ClockSync(t, by)
		},
		OnState: func(st iec103.State, err error) {
			<-ready
			s.run.LinkUp(st == iec103.StateUp)
			if st == iec103.StateUp {
				s.release()
			}
			if err != nil && st != iec103.StateUp {
				s.logf("the link with %s is %s: %v", who, st, err)
			}
		},
		Authorizer: func(_ context.Context, req server.Request) error {
			if s.refuse(req.ASDU) {
				s.st.Request()
				s.st.Refuse()
				return errors.New("no writable indication there")
			}
			return nil
		},
		OnRequest: func(e server.RequestEvent) {
			if e.Outcome == server.OutcomeUndecodable {
				s.st.Request()
				s.st.Refuse()
				s.logf("an undecodable request from %s: %v", who, e.Err)
			}
		},
		Logger: iec60870.NewSlogLogger(iec60870server.LogHandler(s.logf)),
	}
	if cfg.TimeZone == "local" {
		lcfg.Location = time.Local
	}
	if cfg.Line.Listening() || cfg.Line.Transport == "tcp" {
		lcfg.SyncDelay = -1 // not a serial line: no transmission time to add
	}
	if s.rec.enabled() {
		lcfg.Disturbances = s.rec
	}
	lib, err := server.New(rw, lcfg)
	if err != nil {
		s.Fail("the equipment did not start on %s: %v", who, err)
		return
	}
	s.mu.Lock()
	s.lib = lib
	s.mu.Unlock()
	close(ready)
	<-lib.Done()
	if err := lib.Err(); err != nil {
		s.logf("the equipment on %s stopped: %v", who, err)
	}
	_ = lib.Close()
	s.mu.Lock()
	s.lib = nil
	s.mu.Unlock()
}

// release passes the held changes to the equipment whose link the controlling system has just reset, each with the
// time it was made (on the equipment's clock).
func (s *Server) release() {
	s.mu.Lock()
	lib, hs := s.lib, s.held
	if lib != nil {
		s.held = nil
	}
	s.mu.Unlock()
	if lib == nil {
		return
	}
	for _, h := range hs {
		if err := lib.Send(timeTagged(lib, h.fun, h.inf, h.dpi, h.at), server.Class1); err != nil {
			s.Fail("a held event was not queued: %v", err)
		}
	}
}

// timeTagged is a spontaneous time-tagged message (ASDU 1) of a change made at at, on the equipment's clock (which
// the controlling system's clock synchronisation sets).
func timeTagged(lib *server.Server, fun, inf int, dpi iec103.DPI, at time.Time) *iec103.ASDU {
	ts := lib.Now()
	ts.Time = ts.Time.Add(at.Sub(time.Now()))
	return iec103.New(iec103.CauseSpontaneous, lib.CommonAddr(), iec103.FunctionType(fun), iec103.InfoNumber(inf), iec103.TimeTagged{DPI: dpi, Time: ts})
}

// refuse tells whether a general command has no writable indication at its function type and information number
// (the authorizer's decision; a negative acknowledgement answers it).
func (s *Server) refuse(a *iec103.ASDU) bool {
	if a.Type != iec103.TypeGeneralCommand {
		return false
	}
	_, ok := s.writableIndication(int(a.Fun), int(a.Inf))
	return !ok
}

func (s *Server) writableIndication(fun, inf int) (Point, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.cfg.Points {
		if p.Kind == KindIndication && p.Writable && p.Fun == fun && p.Inf == inf {
			return p, true
		}
	}
	return Point{}, false
}

// handle answers what the library leaves to the application.
func (s *Server) handle(lib *server.Server, a *iec103.ASDU) {
	switch a.Type {
	case iec103.TypeGIInit:
		s.st.Request()
		_ = lib.AnswerGI(a, s.interrogation(lib)...)
	case iec103.TypeGeneralCommand:
		s.st.Request()
		s.command(lib, a)
	case iec103.TypeGenericCommand:
		s.st.Request()
		s.genericRead(lib, a)
	case iec103.TypeGenericData:
		s.st.Request()
		s.genericWrite(lib, a)
	}
}

// interrogation is every indication as a time-tagged message (the scan number is the library's).
func (s *Server) interrogation(lib *server.Server) []*iec103.ASDU {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*iec103.ASDU
	for _, p := range s.cfg.Points {
		if p.Kind != KindIndication {
			continue
		}
		d := dpi(p, s.values[p.TagID])
		if d == 0 {
			continue // not known yet: not reported
		}
		out = append(out, iec103.New(iec103.CauseGI, lib.CommonAddr(), iec103.FunctionType(p.Fun), iec103.InfoNumber(p.Inf),
			iec103.TimeTagged{DPI: d, Time: lib.Now()}))
	}
	return out
}

// command switches a writable indication through core: acknowledged when written (cause 20), then the change of state
// it made reported (cause 12, remote operation); refused, a negative acknowledgement (cause 21).
func (s *Server) command(lib *server.Server, a *iec103.ASDU) {
	gc, ok := a.Body.(iec103.GeneralCommand)
	p, mapped := s.writableIndication(int(a.Fun), int(a.Inf))
	if !ok || !mapped || (gc.DCO != iec103.DPIOn && gc.DCO != iec103.DPIOff) {
		s.st.Refuse()
		_ = lib.AckCommand(a, false)
		return
	}
	var v any = gc.DCO == iec103.DPIOn
	if p.DataType == "int" {
		v = int64(gc.DCO)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		res, err := s.core.Write(ctx, p.TagID, v, s.run.Status().Peer)
		cancel()
		if err == nil && !res.OK {
			err = errors.New(res.Error)
		}
		if err != nil {
			s.st.Refuse()
			s.Fail("a general command on %s refused: %v", p.Path, err)
			_ = lib.AckCommand(a, false)
			return
		}
		s.st.Command()
		_ = lib.AckCommand(a, true)
		back := value{v: res.Value, q: res.Quality}
		if res.Quality == 0 {
			back = value{v: v, q: drv.QualityGood}
		}
		d := dpi(p, back)
		s.mu.Lock()
		s.values[p.TagID] = back
		s.sent[indicationKey(p)] = d
		s.mu.Unlock()
		if d != 0 {
			_ = lib.Event(iec103.CauseRemoteOperation, iec103.FunctionType(p.Fun), iec103.InfoNumber(p.Inf), d)
		}
	}()
}

// measurands offers the sets of measurands as class 2 data every MeasurandMs (while the last ones were taken).
func (s *Server) measurands(ctx context.Context) {
	for {
		s.mu.Lock()
		every := time.Duration(s.cfg.MeasurandMs) * time.Millisecond
		s.mu.Unlock()
		if every <= 0 {
			every = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		s.mu.Lock()
		lib := s.lib
		s.mu.Unlock()
		if lib == nil || lib.Pending(server.Class2) > 0 {
			continue
		}
		for _, a := range s.sets(lib.CommonAddr()) {
			_ = lib.Send(a, server.Class2)
		}
	}
}

// sets are the measurand rows as their sets, cause cyclic: a position without a row, or a value not good, has its
// error flag set; a value beyond full scale its overflow flag.
func (s *Server) sets(ca uint8) []*iec103.ASDU {
	s.mu.Lock()
	defer s.mu.Unlock()
	type set struct{ fun, inf int }
	var order []set
	vals := map[set][]iec103.MEA{}
	mapped := map[set]int{} // the last position mapped
	for _, p := range s.cfg.Points {
		if p.Kind != KindMeasurand {
			continue
		}
		k := set{p.Fun, p.Inf}
		if _, ok := vals[k]; !ok {
			order = append(order, k)
			n := setSize(p.Inf)
			vals[k] = make([]iec103.MEA, n)
			for i := range vals[k] {
				vals[k][i] = iec103.MEA{Error: true}
			}
		}
		mapped[k] = max(mapped[k], p.Position)
		v := s.values[p.TagID]
		n, ok := number(v.v)
		if !ok || !v.good() || s.stale {
			continue
		}
		vals[k][p.Position-1] = iec103.MEAOf(n / p.scale())
	}
	var out []*iec103.ASDU
	for _, k := range order {
		v := vals[k]
		if k.inf == 148 || setSize(k.inf) == 9 {
			// ASDU 9 may leave out its last values: up to the last one mapped.
			v = v[:mapped[k]]
		}
		out = append(out, iec103.New(iec103.CauseCyclic, ca, iec103.FunctionType(k.fun), iec103.InfoNumber(k.inf),
			iec103.Measurands{Set2: setSize(k.inf) == 9, Values: v}))
	}
	return out
}
