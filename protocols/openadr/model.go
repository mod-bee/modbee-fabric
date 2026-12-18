// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"encoding/json"
	"math"
	"sort"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/timeline"
)

// horizon is how far ahead a program's intervals are laid out: an event that repeats short intervals for years
// is read a week at a time.
const horizon = 8 * 24 * time.Hour

// model is what the VTN last said: the programs and events this VEN may see, laid out in time, and its own reports.
type model struct {
	programs []oadr.Program
	events   []oadr.Event
	reports  []oadr.Report
	rows     map[string][]row // by program ID: every interval of its events, in time order
}

// row is one payload over one period, of one event.
type row struct {
	timeline.Row
	event    *oadr.Event
	priority int // the event's; lower is more important, and an event without one comes last
}

func (m *model) eventCount() int { return len(m.events) }

// lay lays out every event's intervals, from `start` (the time a "now" start of an event stands for).
func (m *model) lay(now time.Time, start func(oadr.Event) time.Time) {
	m.rows = map[string][]row{}
	for i := range m.events {
		e := &m.events[i]
		t, err := timeline.OfEvent(*e, timeline.Options{Now: start(*e), SubIntervals: true, Until: now.Add(horizon)})
		if err != nil && len(t) == 0 {
			continue // an event whose intervals say no time is not laid out
		}
		pri := math.MaxInt
		if e.Priority != nil {
			pri = *e.Priority
		}
		for _, r := range t {
			m.rows[e.ProgramID] = append(m.rows[e.ProgramID], row{Row: r, event: e, priority: pri})
		}
	}
	for _, rs := range m.rows {
		sort.SliceStable(rs, func(i, j int) bool { return rs[i].Start.Before(rs[j].Start) })
	}
}

// nextChange is the first start or end of an interval after t (zero: none): the time a point may read otherwise.
func (m *model) nextChange(t time.Time) time.Time {
	var next time.Time
	for _, rs := range m.rows {
		for _, r := range rs {
			for _, at := range []time.Time{r.Start, r.End} {
				if at.After(t) && (next.IsZero() || at.Before(next)) {
					next = at
				}
			}
		}
	}
	return next
}

func (m *model) program(name string) *oadr.Program {
	for i := range m.programs {
		if m.programs[i].Name == name {
			return &m.programs[i]
		}
	}
	return nil
}

func covers(r row, t time.Time) bool {
	return !r.Start.After(t) && (r.End.IsZero() || t.Before(r.End))
}

// better: which of two rows speaks for its program, the more important event first, then the later one.
func better(a, b row) bool {
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	return a.event.Created.After(b.event.Created)
}

// now is the row of this payload type in force at t (any type when typ is ""), or nil.
func (m *model) now(programID, typ string, t time.Time) *row {
	var best *row
	for i, r := range m.rows[programID] {
		if (typ == "" || r.Type == typ) && covers(r, t) && (best == nil || better(r, *best)) {
			best = &m.rows[programID][i]
		}
	}
	return best
}

// next is the first row of this payload type that starts after t.
func (m *model) next(programID, typ string, t time.Time) *row {
	var best *row
	for i, r := range m.rows[programID] {
		if r.Type != typ || !r.Start.After(t) {
			continue
		}
		if best == nil || r.Start.Before(best.Start) || r.Start.Equal(best.Start) && better(r, *best) {
			best = &m.rows[programID][i]
		}
	}
	return best
}

// plain is a payload's values as the gateway holds them: one value as itself, several (or a point) as JSON.
func plain(vs []oadr.Value) any {
	one := func(v oadr.Value) any {
		switch v.Kind() {
		case oadr.KindNumber:
			n, _ := v.Number()
			return n
		case oadr.KindBool:
			b, _ := v.Bool()
			return b
		case oadr.KindPoint:
			p, _ := v.Point()
			return map[string]float64{"x": p.X, "y": p.Y}
		}
		s, _ := v.Text()
		return s
	}
	if len(vs) == 1 {
		return one(vs[0])
	}
	out := make([]any, len(vs))
	for i, v := range vs {
		out[i] = one(v)
	}
	return out
}

// as converts a value to the point's wire type, or says it cannot.
func as(it *pb.Item, v any, ts int64) *pb.Value {
	id := it.GetItemId()
	switch it.GetWireType() {
	case pb.WireType_JSON:
		return jsonValue(id, v, ts)
	case pb.WireType_STRING:
		if s, ok := v.(string); ok {
			return drv.ToValue(id, s, ts)
		}
		return drv.ToValue(id, jsonText(v), ts)
	case pb.WireType_BOOL:
		switch x := v.(type) {
		case bool:
			return drv.ToValue(id, x, ts)
		case float64:
			return drv.ToValue(id, x != 0, ts)
		}
	case pb.WireType_INT64, pb.WireType_INT32:
		if x, ok := v.(float64); ok && x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return drv.ToValue(id, int64(x), ts)
		}
		if x, ok := v.(bool); ok {
			return drv.ToValue(id, map[bool]int64{false: 0, true: 1}[x], ts)
		}
	default:
		switch x := v.(type) {
		case float64:
			return drv.ToValue(id, x, ts)
		case bool:
			return drv.ToValue(id, map[bool]float64{false: 0, true: 1}[x], ts)
		}
	}
	return drv.Bad(id, drv.QualityBad, ts)
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// jsonValue is a value of the JSON wire type, a lone number or text included.
func jsonValue(id uint32, v any, ts int64) *pb.Value {
	b, err := json.Marshal(v)
	if err != nil {
		return drv.Bad(id, drv.QualityBad, ts)
	}
	return &pb.Value{ItemId: id, Quality: drv.QualityGood, SourceTsMs: ts, V: &pb.Value_Json{Json: string(b)}}
}

// value reads one point at t. A payload no event gives at t reads Bad: there is no value then.
func (m *model) value(it *pb.Item, p point, t time.Time) *pb.Value {
	ts := t.UnixMilli()
	bad := drv.Bad(it.GetItemId(), drv.QualityBad, ts)
	prog := m.program(p.program)
	if prog == nil {
		return bad
	}
	switch p.kind {
	case kindValue, kindNext:
		r := m.now(prog.ID, p.payload, t)
		if p.kind == kindNext {
			r = m.next(prog.ID, p.payload, t)
		}
		if r == nil || len(r.Values) == 0 {
			return bad
		}
		return as(it, plain(r.Values), ts)
	case kindActive:
		return drv.ToValue(it.GetItemId(), m.now(prog.ID, "", t) != nil, ts)
	case kindEvent:
		name := ""
		if r := m.now(prog.ID, "", t); r != nil {
			name = r.event.Name
		}
		return drv.ToValue(it.GetItemId(), name, ts)
	case kindSchedule:
		return jsonValue(it.GetItemId(), m.schedule(prog.ID), ts)
	case kindReport:
		if v, ok := m.reported(prog.ID, p); ok {
			return as(it, v, ts)
		}
	}
	return bad
}

// schedule is a program's intervals as JSON rows, for a table or a calendar.
func (m *model) schedule(programID string) []map[string]any {
	out := []map[string]any{}
	for _, r := range m.rows[programID] {
		x := map[string]any{"event": r.event.Name, "interval": r.IntervalID, "start": r.Start.UTC().Format(time.RFC3339), "type": r.Type, "value": plain(r.Values)}
		if !r.End.IsZero() {
			x["end"] = r.End.UTC().Format(time.RFC3339)
		}
		if r.event.Priority != nil {
			x["priority"] = *r.event.Priority
		}
		out = append(out, x)
	}
	return out
}

// reported is the last value of a report point this VEN sent for the program, as the VTN holds it.
func (m *model) reported(programID string, p point) (any, bool) {
	var best *oadr.Report
	for i := range m.reports {
		r := &m.reports[i]
		if m.programOf(*r) == programID && reportHas(*r, p) && (best == nil || r.Modified.After(best.Modified)) {
			best = r
		}
	}
	if best == nil {
		return nil, false
	}
	res := resourceOf(best, p.resourceName())
	if res == nil {
		return nil, false
	}
	var at time.Time
	var v any
	found := false
	for _, iv := range res.Intervals {
		for _, pl := range iv.Payloads {
			if pl.Type != p.payload || len(pl.Values) == 0 {
				continue
			}
			when := time.Time{}
			if iv.IntervalPeriod != nil && iv.IntervalPeriod.Start != nil {
				when = *iv.IntervalPeriod.Start
			}
			if !found || !when.Before(at) {
				at, v, found = when, plain(pl.Values), true
			}
		}
	}
	return v, found
}

// programOf is the program a report is about: its own (3.0.1), else its event's.
func (m *model) programOf(r oadr.Report) string {
	if r.ProgramID != "" {
		return r.ProgramID
	}
	for _, e := range m.events {
		if e.ID == r.EventID {
			return e.ProgramID
		}
	}
	return ""
}

func (p point) resourceName() string {
	if p.resource == "" {
		return oadr.AggregatedReport
	}
	return p.resource
}

func reportHas(r oadr.Report, p point) bool { return resourceOf(&r, p.resourceName()) != nil }

func resourceOf(r *oadr.Report, name string) *oadr.ReportResource {
	for i := range r.Resources {
		if r.Resources[i].ResourceName == name {
			return &r.Resources[i]
		}
	}
	return nil
}
