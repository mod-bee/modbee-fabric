// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870server

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// WriteResult is core's answer to a controlling station's command: the device's read-back when it was done; Unknown
// when the map has no commandable point of the tag (answered "unknown object address"), else a refusal (a negative
// confirmation).
type WriteResult struct {
	OK      bool   `json:"ok"`
	Unknown bool   `json:"unknown"`
	Error   string `json:"error"`
	Value   any    `json:"value"`
	Quality int    `json:"quality"`
}

// Core is core's write path, as the station sees it.
type Core interface {
	Write(ctx context.Context, tagID string, v any, client string) (WriteResult, error)
}

// Peer is the controlling station a request came from, as its line answers it.
type Peer interface {
	Confirm(req *asdu.ASDU) error
	Negative(req *asdu.ASDU) error
	Reject(req *asdu.ASDU, cause asdu.Cause) error
	Reply(req *asdu.ASDU, cause asdu.Cause, negative bool) error
	Terminate(req *asdu.ASDU) error
	// Send sends an answer (the objects of an interrogation, a read).
	Send(a *asdu.ASDU) error
	// ID keeps its selections apart from another station's; Name is who it is in the audit, Where where it is on its
	// line (an address and port, a serial line) for the status.
	ID() uint64
	Name() string
	Where() string
	Context() context.Context
}

// Line carries the station's own reports (spontaneous, return information, end of initialisation).
type Line interface {
	Report(a *asdu.ASDU) error
	// ClearEvents drops the reports not yet sent: the time-tagged ones of the peer's (QRP 2), or all (peer nil); -1
	// when its queue cannot be cleared.
	ClearEvents(p Peer, timeTagged bool) int
	// Reinitialised is told after a general reset of the process has been confirmed and announced.
	Reinitialised()
}

// Rules are the settings the station answers by.
type Rules struct {
	Layout Layout
	// SelectTimeout is how long a selected command waits for its execution.
	SelectTimeout time.Duration
	// ShortPulse and LongPulse are how long a single command's short and long pulse hold the commanded state.
	ShortPulse, LongPulse time.Duration
	// TimeTaggedCommands takes the commands with CP56Time2a (58..64, IEC 104 only); without, they are an unknown type.
	TimeTaggedCommands bool
	// Delay is IEC 101's delay acquisition: answered, and the delay a controlling station sets kept.
	Delay bool
}

type addrKey struct {
	ca  asdu.CommonAddr
	ioa asdu.IOA
}

// selection is a command selected and waiting for its execution, by one controlling station.
type selection struct {
	obj      asdu.InformationObject
	deadline time.Time
}

type selKey struct {
	peer uint64
	at   addrKey
}

// Station is the controlled station's application: its points, their values, the commands in progress.
type Station struct {
	core Core
	logf func(string, ...any)
	st   *Stats

	mu       sync.Mutex
	rules    Rules
	line     Line
	points   []*point
	objects  map[addrKey]*point
	commands map[addrKey]*point
	byTag    map[string][]*point
	values   map[string]value
	stale    bool
	primed   bool
	selected map[selKey]selection
	delay    uint16
	// commanded: tags a command wrote, until when their next change is its return information (cause 11).
	commanded map[string]time.Time
}

// returnWait is how long a command's write may take to reach the program and come back as the point's change: the
// change within it is the command's return information, a later one spontaneous.
const returnWait = 10 * time.Second

// NewStation is a station that commands through core and counts in st.
func NewStation(core Core, st *Stats, logf func(string, ...any)) *Station {
	return &Station{core: core, st: st, logf: logf, objects: map[addrKey]*point{}, commands: map[addrKey]*point{},
		byTag: map[string][]*point{}, values: map[string]value{}, selected: map[selKey]selection{}, commanded: map[string]time.Time{}}
}

// SetLine is where the station's reports go from now (nil: nowhere, while its line is down).
func (s *Station) SetLine(l Line) {
	s.mu.Lock()
	s.line = l
	s.mu.Unlock()
}

// SetRules changes the settings the station answers by.
func (s *Station) SetRules(r Rules) {
	s.mu.Lock()
	s.rules = r
	s.mu.Unlock()
}

// Primed tells whether core's first values have come (the station's points are known).
func (s *Station) Primed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.primed
}

// CommonAddrs are the stations of the map, in order.
func (s *Station) CommonAddrs() []asdu.CommonAddr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commonAddrs()
}

func (s *Station) commonAddrs() []asdu.CommonAddr {
	seen := map[asdu.CommonAddr]bool{}
	var out []asdu.CommonAddr
	for _, p := range s.points {
		if !seen[p.ca] {
			seen[p.ca] = true
			out = append(out, p.ca)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// SetPoints serves a map, checked against the limits of the station's layout: what a point reported carries over
// while its tag, address and type stay.
func (s *Station) SetPoints(rows []Point) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := CheckPoints(rows, LimitsOf(s.rules.Layout.Params)); err != nil {
		return err
	}
	old := map[string]*point{}
	for _, p := range s.points {
		old[p.key()] = p
	}
	points := make([]*point, 0, len(rows))
	objects, commands, byTag := map[addrKey]*point{}, map[addrKey]*point{}, map[string][]*point{}
	for _, row := range rows {
		p := &point{Point: row, ca: asdu.CommonAddr(row.CommonAddress), ioa: asdu.IOA(row.IOA), cmd: asdu.IOA(row.commandIOA())}
		if o := old[p.key()]; o != nil {
			p.sent, p.param, p.frozen, p.counter = o.sent, o.param, o.frozen, o.counter
		} else if v, ok := s.values[row.TagID]; ok && s.primed {
			now, _ := p.changed(v, s.stale) // a point new to the map: what it holds now is its baseline
			p.sent = &now
		}
		points = append(points, p)
		objects[addrKey{p.ca, p.ioa}] = p
		if p.Writable {
			commands[addrKey{p.ca, p.cmd}] = p
		}
		byTag[row.TagID] = append(byTag[row.TagID], p)
	}
	s.points, s.objects, s.commands, s.byTag = points, objects, commands, byTag
	return nil
}

// Initialized reports an end of initialisation for each station (cause: local power on or remote reset): the
// controlling station interrogates it.
func (s *Station) Initialized(cause uint8) {
	s.mu.Lock()
	line, cas := s.line, s.commonAddrs()
	s.mu.Unlock()
	if line == nil {
		return
	}
	for _, ca := range cas {
		_ = line.Report(asdu.New(asdu.CauseInitialized, ca, asdu.EndOfInitialization{Cause: cause}))
	}
}

// SetValues takes tags' live values (core's first message holds them all: that is the baseline, reported by
// interrogation; each change after it is reported spontaneously, as its point's rules say). It tells whether these
// were the first.
func (s *Station) SetValues(vals []northbound.Value) bool {
	s.mu.Lock()
	first := !s.primed
	s.primed, s.stale = true, false
	var events, returned []item
	now := time.Now()
	for _, nv := range vals {
		v := value{v: nv.V, q: nv.Q, t: nv.T}
		s.values[nv.ID] = v
		to := &events // where its changes go
		if until, ok := s.commanded[nv.ID]; ok {
			if now.Before(until) {
				to = &returned
			}
			delete(s.commanded, nv.ID) // its change, or none: only the first is the command's
		}
		for _, p := range s.byTag[nv.ID] {
			r, changed := p.changed(v, false)
			if p.sent == nil || first {
				p.sent = &r
				if !first {
					*to = append(*to, item{p.ca, p.object(v, false, stamp(p, v, now))})
				}
				continue
			}
			if changed {
				p.sent = &r
				*to = append(*to, item{p.ca, p.object(v, false, stamp(p, v, now))})
			}
		}
	}
	line, layout := s.line, s.rules.Layout
	s.mu.Unlock()
	s.report(line, layout, asdu.CauseReturnRemote, returned)
	s.report(line, layout, asdu.CauseSpontaneous, events)
	return first
}

// SetStale marks every point not topical (core's values stopped coming) and reports the change.
func (s *Station) SetStale() {
	s.mu.Lock()
	if s.stale || !s.primed {
		s.mu.Unlock()
		return
	}
	s.stale = true
	var events []item
	now := time.Now()
	for _, p := range s.points {
		v := s.values[p.TagID]
		r, changed := p.changed(v, true)
		if changed {
			p.sent = &r
			events = append(events, item{p.ca, p.object(v, true, stamp(p, value{}, now))})
		}
	}
	line, layout := s.line, s.rules.Layout
	s.mu.Unlock()
	s.report(line, layout, asdu.CauseSpontaneous, events)
}

// Cyclic reports the measured values of the map (without time tags) with the cause given: IEC 101's periodic
// (cyclic) transmission or background scan.
func (s *Station) Cyclic(cause asdu.Cause) {
	s.mu.Lock()
	var items []item
	for _, p := range s.points {
		if p.Type == TypeNormalized || p.Type == TypeScaled || p.Type == TypeFloat {
			items = append(items, item{p.ca, p.object(s.values[p.TagID], s.stale, time.Time{})})
		}
	}
	line, layout, primed := s.line, s.rules.Layout, s.primed
	s.mu.Unlock()
	if primed {
		s.report(line, layout, cause, items)
	}
}

// stamp is the time tag of a point's spontaneous report: when the value was read, or now; none where the map has none.
func stamp(p *point, v value, now time.Time) time.Time {
	if !p.TimeTag {
		return time.Time{}
	}
	if v.t > 0 {
		return time.UnixMilli(v.t)
	}
	return now
}

func (s *Station) report(line Line, layout Layout, cause asdu.Cause, events []item) {
	if line == nil || len(events) == 0 {
		return
	}
	for _, a := range layout.pack(cause, events) {
		if err := line.Report(a); err != nil {
			s.st.Fail(s.logf, "an event was not queued: %v", err)
		}
	}
}

// Expire drops the selections of a controlling station that went away.
func (s *Station) Expire(peer uint64) {
	s.mu.Lock()
	for k := range s.selected {
		if k.peer == peer {
			delete(s.selected, k)
		}
	}
	s.mu.Unlock()
}

// Types are the control-direction types the station answers under its rules.
func (s *Station) Types() []asdu.TypeID {
	s.mu.Lock()
	r := s.rules
	s.mu.Unlock()
	out := []asdu.TypeID{asdu.C_IC_NA_1, asdu.C_CI_NA_1, asdu.C_RD_NA_1, asdu.C_CS_NA_1, asdu.C_TS_NA_1, asdu.C_RP_NA_1,
		asdu.P_ME_NA_1, asdu.P_ME_NB_1, asdu.P_ME_NC_1, asdu.P_AC_NA_1,
		asdu.C_SC_NA_1, asdu.C_DC_NA_1, asdu.C_RC_NA_1, asdu.C_SE_NA_1, asdu.C_SE_NB_1, asdu.C_SE_NC_1, asdu.C_BO_NA_1}
	if r.TimeTaggedCommands {
		out = append(out, asdu.C_TS_TA_1, asdu.C_SC_TA_1, asdu.C_DC_TA_1, asdu.C_RC_TA_1, asdu.C_SE_TA_1, asdu.C_SE_TB_1, asdu.C_SE_TC_1, asdu.C_BO_TA_1)
	}
	if r.Delay {
		out = append(out, asdu.C_CD_NA_1)
	}
	return out
}

// Refusal is the cause a request is refused with before the station handles it (a type the station does not take,
// a command to the broadcast address or to an address the map has no command at), or 0. A library's authorizer asks
// it; Handle refuses the same again.
func (s *Station) Refusal(req *asdu.ASDU) asdu.Cause {
	known := false
	for _, t := range s.Types() {
		if t == req.Type {
			known = true
			break
		}
	}
	if !known || len(req.Objects) == 0 {
		return asdu.CauseUnknownType
	}
	if !isCommand(req.Type) {
		return 0
	}
	if s.broadcast(req) {
		return asdu.CauseUnknownCommonAddr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commands[addrKey{req.CommonAddr, req.First().Address()}] == nil {
		return asdu.CauseUnknownIOA
	}
	return 0
}

func isCommand(t asdu.TypeID) bool {
	return (t >= asdu.C_SC_NA_1 && t <= asdu.C_BO_NA_1) || (t >= asdu.C_SC_TA_1 && t <= asdu.C_BO_TA_1)
}

// Handle answers a control-direction ASDU; a type it does not take is refused "unknown type identification".
func (s *Station) Handle(p Peer, req *asdu.ASDU) {
	known := false
	for _, t := range s.Types() {
		if t == req.Type {
			known = true
			break
		}
	}
	if !known || len(req.Objects) == 0 {
		s.st.Request()
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownType)
		return
	}
	switch req.Type {
	case asdu.C_IC_NA_1:
		s.interrogate(p, req)
	case asdu.C_CI_NA_1:
		s.counterInterrogate(p, req)
	case asdu.C_RD_NA_1:
		s.read(p, req)
	case asdu.C_CS_NA_1:
		s.clockSync(p, req)
	case asdu.C_TS_NA_1, asdu.C_TS_TA_1:
		s.st.Request()
		_ = p.Confirm(req)
	case asdu.C_RP_NA_1:
		s.resetProcess(p, req)
	case asdu.C_CD_NA_1:
		s.delayAcquisition(p, req)
	case asdu.P_ME_NA_1, asdu.P_ME_NB_1, asdu.P_ME_NC_1, asdu.P_AC_NA_1:
		s.parameter(p, req)
	default:
		s.command(p, req)
	}
}

// ── what the controlling stations ask ─────────────────────────────────────────────────────────────────────────────

// stations are the stations a request addresses: its own, or every station of the map for the broadcast address.
func (s *Station) stations(req *asdu.ASDU) []asdu.CommonAddr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.rules.Layout.Params.IsBroadcast(req.CommonAddr) {
		return []asdu.CommonAddr{req.CommonAddr}
	}
	return s.commonAddrs()
}

func (s *Station) broadcast(req *asdu.ASDU) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rules.Layout.Params.IsBroadcast(req.CommonAddr)
}

// as is a request as addressed to one station (a broadcast is answered per station).
func as(req *asdu.ASDU, ca asdu.CommonAddr) *asdu.ASDU {
	r := *req
	r.CommonAddr = ca
	return &r
}

func (s *Station) answer(p Peer, cause asdu.Cause, items []item) error {
	s.mu.Lock()
	layout := s.rules.Layout
	s.mu.Unlock()
	for _, a := range layout.pack(cause, items) {
		if err := p.Send(a); err != nil {
			return err
		}
	}
	return nil
}

// station and group interrogation: confirmed, the points (without time tags, integrated totals left out), terminated.
func (s *Station) interrogate(p Peer, req *asdu.ASDU) {
	s.st.Request()
	qoi := req.First().(asdu.Interrogation).Qualifier
	group := int(qoi) - int(asdu.QOIStation)
	if group < 0 || group > 16 {
		s.st.Refuse()
		_ = p.Negative(req)
		return
	}
	if req.Cause == asdu.CauseDeactivation {
		_ = p.Confirm(req)
		return
	}
	for _, ca := range s.stations(req) {
		r := as(req, ca)
		_ = p.Confirm(r)
		s.mu.Lock()
		var items []item
		for _, pt := range s.points {
			if pt.ca == ca && pt.Type != TypeTotal && (group == 0 || pt.Group == group) {
				items = append(items, item{ca, pt.object(s.values[pt.TagID], s.stale, time.Time{})})
			}
		}
		s.mu.Unlock()
		if s.answer(p, qoi.Cause(), items) != nil {
			return
		}
		_ = p.Terminate(r)
	}
}

// counter interrogation: a read sends the counters (their frozen values where frozen); a freeze keeps the value now
// and counts the sequence number; a reset is refused (the counter is a device's, behind the gateway).
func (s *Station) counterInterrogate(p Peer, req *asdu.ASDU) {
	s.st.Request()
	q := req.First().(asdu.CounterInterrogation)
	group := 0
	switch {
	case q.Request >= asdu.CounterGroup1 && q.Request <= asdu.CounterGroup4:
		group = int(q.Request)
	case q.Request != asdu.CounterGeneral:
		s.st.Refuse()
		_ = p.Negative(req)
		return
	}
	if q.Freeze == asdu.FreezeWithReset || q.Freeze == asdu.FreezeResetOnly || req.Cause == asdu.CauseDeactivation {
		s.st.Refuse()
		_ = p.Negative(req)
		return
	}
	for _, ca := range s.stations(req) {
		r := as(req, ca)
		s.mu.Lock()
		var items []item
		for _, pt := range s.points {
			if pt.ca != ca || pt.Type != TypeTotal || (group != 0 && pt.Group != group) {
				continue
			}
			v := s.values[pt.TagID]
			if q.Freeze == asdu.FreezeWithoutReset {
				pt.frozen = &v
				pt.counter = (pt.counter + 1) % 32
				continue
			}
			if pt.frozen != nil {
				v = *pt.frozen
			}
			items = append(items, item{ca, pt.object(v, s.stale, time.Time{})})
		}
		s.mu.Unlock()
		_ = p.Confirm(r) // a freeze is done once it is confirmed
		if s.answer(p, q.Cause(), items) != nil {
			return
		}
		_ = p.Terminate(r)
	}
}

// read: the point's value now, without a time tag.
func (s *Station) read(p Peer, req *asdu.ASDU) {
	s.st.Request()
	if s.broadcast(req) {
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownCommonAddr)
		return
	}
	s.mu.Lock()
	pt := s.objects[addrKey{req.CommonAddr, req.First().Address()}]
	var obj asdu.InformationObject
	if pt != nil {
		obj = pt.object(s.values[pt.TagID], s.stale, time.Time{})
	}
	s.mu.Unlock()
	if pt == nil {
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownIOA)
		return
	}
	_ = p.Send(asdu.New(asdu.CauseRequest, req.CommonAddr, obj))
}

// clock synchronisation: confirmed; the gateway keeps its own clock (its system's), the difference is reported.
func (s *Station) clockSync(p Peer, req *asdu.ASDU) {
	s.st.Request()
	t := req.First().(asdu.ClockSync).Time
	if t.Invalid || t.Time.IsZero() {
		s.st.Refuse()
		_ = p.Negative(req)
		return
	}
	s.st.ClockSync(t.Time, p.Where())
	_ = p.Confirm(req)
}

// delay acquisition (IEC 101): an activation is confirmed with the delay the station has (the controlling station
// measures the round trip from it); a delay sent spontaneously is kept and not answered.
func (s *Station) delayAcquisition(p Peer, req *asdu.ASDU) {
	s.st.Request()
	d := req.First().(asdu.DelayAcquisition)
	switch req.Cause {
	case asdu.CauseSpontaneous:
		s.mu.Lock()
		s.delay = d.Delay
		s.mu.Unlock()
	case asdu.CauseActivation:
		_ = p.Confirm(req)
	default:
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownCause)
	}
}

// resetProcess: QRP 2 clears the events with a time tag not yet sent to the controlling station; QRP 1, the general
// reset, is the remote initialisation of the controlled station: confirmed, its run-time state (selections, frozen
// counters, loaded thresholds, every queued event) dropped, and an end of initialisation (remote reset) reported for
// each station; the line is told (an IEC 104 server closes its connections). The devices behind the gateway are not
// reset.
func (s *Station) resetProcess(p Peer, req *asdu.ASDU) {
	s.st.Request()
	s.mu.Lock()
	line := s.line
	s.mu.Unlock()
	switch req.First().(asdu.ResetProcess).Qualifier {
	case asdu.ResetPendingEvents:
		n := -1
		if line != nil {
			n = line.ClearEvents(p, true)
		}
		if n < 0 { // a line whose queue cannot be cleared
			s.st.Refuse()
			_ = p.Negative(req)
			return
		}
		s.logf("%s reset the pending events with a time tag: %d dropped", p.Name(), n)
		_ = p.Confirm(req)
	case asdu.ResetProcessGeneral:
		_ = p.Confirm(req)
		s.logf("%s reset the process: the station initialises again", p.Name())
		s.mu.Lock()
		clear(s.selected)
		for _, pt := range s.points {
			pt.param, pt.frozen, pt.counter = 0, nil, 0
			r, _ := pt.changed(s.values[pt.TagID], s.stale)
			pt.sent = &r
		}
		s.mu.Unlock()
		if line != nil {
			line.ClearEvents(nil, false)
		}
		s.Initialized(asdu.InitRemoteReset)
		if line != nil {
			line.Reinitialised()
		}
	default:
		s.st.Refuse()
		_ = p.Negative(req)
	}
}

// parameter: a threshold (P_ME_*) of a measured value becomes its deadband (until the map changes it, or a parameter
// "not in operation" gives the map's back); other kinds of parameter are refused. An activation is confirmed.
func (s *Station) parameter(p Peer, req *asdu.ASDU) {
	s.st.Request()
	if req.Type == asdu.P_AC_NA_1 {
		if q := req.First().(asdu.ParameterActivation).Qualifier; q >= 1 && q <= 2 {
			_ = p.Confirm(req)
			return
		}
		s.st.Refuse()
		_ = p.Negative(req)
		return
	}
	var n float64
	var qpm uint8
	var want string
	switch o := req.First().(type) {
	case asdu.ParameterNormalized:
		n, qpm, want = o.Value.Float64(), o.Qualifier, TypeNormalized
	case asdu.ParameterScaled:
		n, qpm, want = float64(o.Value), o.Qualifier, TypeScaled
	case asdu.ParameterFloat:
		n, qpm, want = float64(o.Value), o.Qualifier, TypeFloat
	}
	s.mu.Lock()
	pt := s.objects[addrKey{req.CommonAddr, req.First().Address()}]
	ok := pt != nil && pt.Type == want && qpm&0x3F == asdu.ParameterThreshold && n >= 0 && !math.IsInf(n, 0)
	if ok {
		if qpm&0x80 != 0 { // POP: not in operation
			pt.param = 0
		} else {
			pt.param = n
		}
	}
	s.mu.Unlock()
	switch {
	case pt == nil:
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownIOA)
	case !ok:
		s.st.Refuse()
		_ = p.Negative(req)
	default:
		_ = p.Confirm(req)
	}
}

func (r Rules) pulse(q asdu.CommandQualifier) time.Duration {
	switch q {
	case asdu.QualifierShortPulse:
		if r.ShortPulse > 0 {
			return r.ShortPulse
		}
		return 500 * time.Millisecond
	case asdu.QualifierLongPulse:
		if r.LongPulse > 0 {
			return r.LongPulse
		}
		return 2 * time.Second
	}
	return 0
}

func (r Rules) selectTimeout() time.Duration {
	if r.SelectTimeout > 0 {
		return r.SelectTimeout
	}
	return 10 * time.Second
}

// command: a select is kept for its execution (the select timeout); an execution — direct where the map allows it,
// else the one selected before — goes through core's write path; confirmed when done, then terminated and the
// device's read-back reported (return information, cause 11); refused, a negative confirmation. A deactivation drops
// the selection.
func (s *Station) command(p Peer, req *asdu.ASDU) {
	s.st.Request()
	if s.broadcast(req) {
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownCommonAddr)
		return
	}
	obj := req.First()
	at := addrKey{req.CommonAddr, obj.Address()}
	sk := selKey{p.ID(), at}
	s.mu.Lock()
	pt := s.commands[at]
	if pt == nil {
		s.mu.Unlock()
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownIOA)
		return
	}
	v, sel, err := pt.commandValue(obj, s.values[pt.TagID])
	qu, qerr := qualifier(obj)
	if err == nil {
		err = qerr
	}
	if errors.Is(err, errNotThisCommand) {
		s.mu.Unlock()
		s.st.Refuse()
		_ = p.Reject(req, asdu.CauseUnknownType)
		return
	}
	if req.Cause == asdu.CauseDeactivation {
		_, had := s.selected[sk]
		delete(s.selected, sk)
		s.mu.Unlock()
		if had {
			_ = p.Confirm(req)
		} else {
			s.st.Refuse()
			_ = p.Negative(req)
		}
		return
	}
	if err != nil {
		s.mu.Unlock()
		s.st.Refuse()
		s.logf("refused %s from %s on %s: %v", req.Type, p.Name(), pt.Path, err)
		_ = p.Negative(req)
		return
	}
	if sel {
		s.selected[sk] = selection{obj: withoutSelect(obj), deadline: time.Now().Add(s.rules.selectTimeout())}
		s.mu.Unlock()
		_ = p.Confirm(req)
		return
	}
	held, had := s.selected[sk]
	delete(s.selected, sk)
	selectedFirst := had && time.Now().Before(held.deadline) && sameCommand(held.obj, obj)
	// A short or long pulse of a single command: the commanded state for the pulse's time, then the opposite. A double
	// and a step command's pulse is the duration of the device's own output (the state it commands stays): held.
	var pulse time.Duration
	if _, single := obj.(asdu.SingleCommand); single {
		pulse = s.rules.pulse(qu)
	}
	s.mu.Unlock()
	if pt.Select && !selectedFirst {
		s.st.Refuse()
		s.logf("refused %s from %s on %s: it is selected before it is executed", req.Type, p.Name(), pt.Path)
		_ = p.Negative(req)
		return
	}
	go s.execute(p, req, pt, v, pulse)
}

// execute writes a command through core: confirmed when written, its read-back reported as return information; a
// pulse writes the opposite state when it has run (the controlling station gone or not), and the command terminates
// after it.
func (s *Station) execute(p Peer, req *asdu.ASDU, pt *point, v any, pulse time.Duration) {
	client := p.Name()
	ctx, cancel := context.WithTimeout(p.Context(), 15*time.Second)
	res, err := s.core.Write(ctx, pt.TagID, v, client)
	cancel()
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}
	if err != nil {
		s.st.Refuse()
		s.st.Fail(s.logf, "%s from %s on %s refused: %v", req.Type, client, pt.Path, err)
		if res.Unknown {
			_ = p.Reject(req, asdu.CauseUnknownIOA)
		} else {
			_ = p.Negative(req)
		}
		return
	}
	s.st.Command()
	_ = p.Confirm(req)
	s.returnInfo(pt, res)
	if pulse > 0 {
		time.Sleep(pulse)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		res, err = s.core.Write(ctx, pt.TagID, opposite(v), client)
		cancel()
		if err == nil && !res.OK {
			err = errors.New(res.Error)
		}
		if err != nil {
			s.st.Refuse()
			s.st.Fail(s.logf, "the end of a %s pulse on %s was not written: %v", req.Type, pt.Path, err)
			_ = p.Reply(req, asdu.CauseActivationTerm, true)
			return
		}
		s.returnInfo(pt, res)
	}
	_ = p.Terminate(req)
}

// returnInfo reports a command's read-back as the point's return information (cause 11), and its new baseline. A write
// without one (it reaches the program at its next run) has the point's next change, within returnWait, reported so.
func (s *Station) returnInfo(pt *point, res WriteResult) {
	if res.Quality == 0 {
		s.mu.Lock()
		s.commanded[pt.TagID] = time.Now().Add(returnWait)
		s.mu.Unlock()
		return
	}
	back := value{v: res.Value, q: res.Quality, t: time.Now().UnixMilli()}
	s.mu.Lock()
	s.values[pt.TagID] = back
	var events []item
	for _, q := range s.byTag[pt.TagID] {
		r, _ := q.changed(back, s.stale)
		q.sent = &r
		events = append(events, item{q.ca, q.object(back, s.stale, stamp(q, back, time.Now()))})
	}
	line, layout := s.line, s.rules.Layout
	s.mu.Unlock()
	s.report(line, layout, asdu.CauseReturnRemote, events)
}

// withoutSelect is a command as its execution carries it.
func withoutSelect(o asdu.InformationObject) asdu.InformationObject {
	switch c := o.(type) {
	case asdu.SingleCommand:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	case asdu.DoubleCommand:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	case asdu.StepCommand:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	case asdu.SetpointNormalized:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	case asdu.SetpointScaled:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	case asdu.SetpointFloat:
		c.Select, c.Time = false, asdu.Timestamp{}
		return c
	}
	return o
}

// sameCommand: an execution is the one selected (its value and qualifier).
func sameCommand(selected, exec asdu.InformationObject) bool {
	return selected == withoutSelect(exec)
}
