// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec102server is the gateway as an IEC 60870-5-102 integrated total station (northbound, on otfabric's
// go-iec60870-5): at the end of each integration period of a record address the counters of its map rows (gateway
// tags) become one period of integrated totals — the reading, or for the periodical reset families the increment
// over the period, with invalid and carry flags — kept in the library's record store (a bounded number per record,
// on disk across restarts) and served to the standard reads; bool tags become single-point information with the
// time of each change. The product specification and the clock are answered by the library, and with the REE
// profile its session (access key, end of session, setting the time, which the gateway notes and does not apply).
// On a serial line: a port of the gateway, a serial server it connects to, or a TCP port.
package iec102server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"sort"
	"sync"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/ree"
	"github.com/otfabric/go-iec60870-5/iec102/server"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// Status is what the server reports to core every five seconds.
type Status struct {
	iec60870server.LineStatus
	// NotQueued are the answers that did not go out whole (the queue was full).
	NotQueued uint64 `json:"notQueued"`
	// Periods are the integration periods held per record address; Session whether an REE session is open.
	Periods map[int]int `json:"periods"`
	Session bool        `json:"session"`
	iec60870server.Counts
}

type value struct {
	v any
	q int
}

func (v value) good() bool { return v.q == drv.QualityGood || v.q == 2 }

// period is one integration period as the gateway keeps it on disk.
type period struct {
	Record int                     `json:"record"`
	Totals iec102.IntegratedTotals `json:"totals"`
}

// Server is the integrated total station.
type Server struct {
	logf  func(string, ...any)
	st    iec60870server.Stats
	run   *iec60870server.Runner
	store *server.Store
	file  string

	mu      sync.Mutex
	cfg     Config
	lib     *server.Server
	session *ree.Session
	values  map[string]value
	bounds  map[int]time.Time  // the end of each record's period last closed
	start   map[string]float64 // a reset total's reading at the start of the period
	periods []period
	primed  bool
}

// New is a server whose periods are kept in file ("": not kept across restarts).
func New(file string, logf func(string, ...any)) *Server {
	s := &Server{logf: logf, run: iec60870server.NewRunner(), store: server.NewStore(), file: file, values: map[string]value{},
		bounds: map[int]time.Time{}, start: map[string]float64{}}
	s.load()
	return s
}

// load puts the periods kept on disk in the store, oldest first.
func (s *Server) load() {
	if s.file == "" {
		return
	}
	b, err := os.ReadFile(s.file)
	if err != nil {
		return
	}
	if err := json.Unmarshal(b, &s.periods); err != nil {
		s.logf("the integration periods in %s are not readable: %v", s.file, err)
		s.periods = nil
		return
	}
	for _, p := range s.periods {
		s.store.AddPeriod(uint8(p.Record), p.Totals)
	}
}

// save writes the periods to disk (atomically).
func (s *Server) save() {
	if s.file == "" {
		return
	}
	b, _ := json.Marshal(s.periods)
	tmp := s.file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, s.file)
		if err != nil {
			s.Fail("the integration periods were not kept: %v", err)
		}
	}
}

// Version is the version of the config being served.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig serves a config: its records and map at once (a record's periods beyond its bound are dropped), its line
// by opening it again when it changed.
func (s *Server) SetConfig(cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	for _, r := range cfg.Records {
		s.trim(r)
	}
	s.mu.Unlock()
	if s.run.Set(cfg.Line, cfg.line()) {
		s.logf("the line's settings changed: opening it again")
	}
	return nil
}

// trim keeps the record's newest periods only (in the store and on disk); the caller holds mu.
func (s *Server) trim(r Record) {
	if s.store.TrimTotals(uint8(r.Record), r.keep()) == 0 {
		return
	}
	n := 0
	for i := len(s.periods) - 1; i >= 0; i-- {
		if s.periods[i].Record == r.Record {
			if n++; n > r.keep() {
				s.periods = append(s.periods[:i], s.periods[i+1:]...)
			}
		}
	}
	s.save()
}

// SetValues takes tags' live values: a single point's change is added to its record with the time it came.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := !s.primed
	s.primed = true
	now := time.Now()
	for _, nv := range vals {
		v := value{v: nv.V, q: nv.Q}
		old, had := s.values[nv.ID]
		s.values[nv.ID] = v
		for _, p := range s.cfg.Points {
			if p.TagID != nv.ID || p.Kind != KindSingle || first || !v.good() {
				continue
			}
			on, prev := truthy(v.v), truthy(old.v)
			if had && old.good() && on == prev {
				continue
			}
			t := now
			if nv.T > 0 {
				t = time.UnixMilli(nv.T)
			}
			s.store.AddSinglePoints(uint8(p.Record), iec102.SinglePoint{Addr: uint8(p.Address), On: on, Time: iec102.TimeBOf(t, s.loc())})
			s.store.TrimPoints(uint8(p.Record), maxSinglePointsKept)
		}
	}
}

func truthy(v any) bool {
	n, ok := number(v)
	return ok && n != 0
}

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

func (s *Server) loc() *time.Location {
	if s.cfg.TimeZone == "local" {
		return time.Local
	}
	return time.UTC
}

// SetStale: core's values stopped coming; the totals of the periods that end meanwhile are invalid.
func (s *Server) SetStale() {
	s.mu.Lock()
	for k, v := range s.values {
		s.values[k] = value{v: v.v, q: drv.QualityStale}
	}
	s.mu.Unlock()
}

// Fail notes an error for the status (and the log).
func (s *Server) Fail(format string, a ...any) { s.st.Fail(s.logf, format, a...) }

// Status is what the server reports to core.
func (s *Server) Status() Status {
	st := Status{LineStatus: s.run.Status(), Counts: s.st.Counts(), Periods: map[int]int{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.periods {
		st.Periods[p.Record]++
	}
	if s.lib != nil {
		st.NotQueued = s.lib.NotQueued()
	}
	if s.session != nil {
		st.Session = s.session.Open()
	}
	return st
}

// Serve serves the line until ctx ends, closing the integration periods as they end; port is the TCP port it listens
// on when the line is one. It returns an error only when it cannot listen.
func (s *Server) Serve(ctx context.Context, port int) error {
	go s.periodsLoop(ctx)
	return s.run.Run(ctx, port, s.serve, s.Fail)
}

// periodsLoop closes each record's integration period at its end (on the clock, in the settings' time zone).
func (s *Server) periodsLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.Tick(now)
		}
	}
}

// Tick closes the periods that ended by now.
func (s *Server) Tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.primed {
		return
	}
	loc := s.loc()
	for _, r := range s.cfg.Records {
		local := now.In(loc)
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
		step := time.Duration(r.PeriodMin) * time.Minute
		end := day.Add(local.Sub(day) / step * step)
		last, ok := s.bounds[r.Record]
		s.bounds[r.Record] = end
		if !ok {
			s.begin(r) // the first period starts now: it is closed at its end
			continue
		}
		if !end.After(last) {
			continue
		}
		s.close(r, end)
	}
}

// begin notes the readings of a record's reset totals at the start of a period.
func (s *Server) begin(r Record) {
	for _, p := range s.cfg.Points {
		if p.Kind == KindTotal && p.Record == r.Record {
			if n, ok := number(s.values[p.TagID].v); ok && s.values[p.TagID].good() {
				s.start[p.TagID] = n
			} else {
				delete(s.start, p.TagID)
			}
		}
	}
}

// close adds the period of a record that ended at end: each total's reading (or increment), its counter width's low
// octets with carry when it went past them, invalid when the tag is not good or (a reset total) had no start.
func (s *Server) close(r Record, end time.Time) {
	limit := math.Pow(2, float64(8*r.Octets))
	var rows []Point
	for _, p := range s.cfg.Points {
		if p.Kind == KindTotal && p.Record == r.Record {
			rows = append(rows, p)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Address < rows[j].Address })
	totals := iec102.IntegratedTotals{T: r.typeID(), Time: iec102.TimeAOf(end, s.loc())}
	for _, p := range rows {
		v := s.values[p.TagID]
		n, ok := number(v.v)
		var q iec102.Quality
		reading := n
		if r.reset() {
			start, had := s.start[p.TagID]
			reading = n - start
			if !had {
				ok = false
			}
			if ok && reading < 0 { // the counter went round: what it counted past its end
				reading += limit
				q |= iec102.QualityCarry
			}
		}
		if !ok || !v.good() {
			q |= iec102.QualityInvalid
			reading = 0
		}
		w := math.Round(reading)
		if w >= limit || w < 0 {
			q |= iec102.QualityCarry
			w = math.Mod(math.Mod(w, limit)+limit, limit)
		}
		totals.Totals = append(totals.Totals, iec102.IntegratedTotal{Addr: uint8(p.Address), Value: uint32(w), Quality: q})
	}
	s.begin(r)
	if len(totals.Totals) == 0 {
		return
	}
	s.store.AddPeriod(uint8(r.Record), totals)
	s.periods = append(s.periods, period{Record: r.Record, Totals: totals})
	s.trim(r)
	s.save()
}

// serve runs the library's station on one connection until it stops.
func (s *Server) serve(rw io.ReadWriteCloser, who string) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	params := iec102.Params{CommonAddrSize: cfg.CommonAddressSize, Location: s.loc()}
	var handler server.Handler
	var session *ree.Session
	if cfg.Profile == "ree" {
		params.Profile = ree.Profile
		session = &ree.Session{Key: uint32(cfg.AccessKey), OnSetTime: func(t iec102.TimeB) {
			at, _ := t.Time(s.loc())
			s.st.Request()
			s.st.ClockSync(at, who)
			s.logf("%s set the time to %s: the gateway keeps its own clock", who, at.Format(time.RFC3339))
		}}
		handler = session
	}
	size := cfg.LinkAddressSize
	if size == 0 {
		size = iec102.NoLinkAddr
	}
	lcfg := server.Config{
		Link: cfg.Timing.Link(), LinkAddrSize: size, LinkAddr: uint16(cfg.LinkAddress), CommonAddr: uint16(cfg.CommonAddress), Params: params,
		ProductSpec: iec102.ProductSpec{Standard: uint8(cfg.Standard), Manufacturer: uint8(cfg.Manufacturer), Product: uint32(cfg.Product)},
		Store:       s.store, Handler: handler, PaceAnswers: true,
		OnState: func(st iec102.State, err error) {
			s.run.LinkUp(st == iec102.StateUp)
			if err != nil && st != iec102.StateUp {
				s.logf("the link with %s is %s: %v", who, st, err)
			}
		},
		OnRequest: func(e server.RequestEvent) {
			s.st.Request()
			if e.Outcome == server.OutcomeUndecodable {
				s.st.Refuse()
				s.logf("an undecodable request from %s: %v", who, e.Err)
			}
		},
		Logger: iec60870.NewSlogLogger(iec60870server.LogHandler(s.logf)),
	}
	lib, err := server.New(rw, lcfg)
	if err != nil {
		s.Fail("the station did not start on %s: %v", who, err)
		return
	}
	s.mu.Lock()
	s.lib, s.session = lib, session
	s.mu.Unlock()
	<-lib.Done()
	if err := lib.Err(); err != nil && !errors.Is(err, io.EOF) {
		s.logf("the station on %s stopped: %v", who, err)
	}
	_ = lib.Close()
	s.mu.Lock()
	s.lib, s.session = nil, nil
	s.mu.Unlock()
}
