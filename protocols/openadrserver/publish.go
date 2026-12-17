// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadrserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/client"
)

// marker is the attribute of a program the gateway publishes: one without it is a Business Logic client's own, and
// the gateway leaves it alone.
const marker = "MODBEE_GATEWAY"

// liveEvent is the name of each program's event that carries its tags' values.
const liveEvent = "live"

func ours(p oadr.Program) bool {
	for _, a := range p.Attributes {
		if a.Type == marker {
			return true
		}
	}
	return false
}

func all[T any](ctx context.Context, search func(context.Context, client.Page) ([]T, error)) ([]T, error) {
	var out []T
	for x, err := range client.Each(ctx, search) {
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// payloadValue is a tag's value as a payload holds it, or false when it has none (bad quality, no value, a value
// OpenADR cannot carry).
func payloadValue(v northbound.Value, ok bool) (oadr.Value, bool) {
	if !ok || v.Q != 0 && v.Q != 192 || v.V == nil {
		return oadr.Value{}, false
	}
	switch x := v.V.(type) {
	case bool:
		return oadr.Bool(x), true
	case string:
		return oadr.String(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return oadr.Value{}, false
		}
		return oadr.Number(x), true
	case int64:
		return oadr.Number(float64(x)), true
	}
	return oadr.Value{}, false
}

// publish makes the VTN's programs, VENs and live events what the config and the tags' values say.
func (s *Server) publish(ctx context.Context) error {
	s.mu.Lock()
	cfg := s.cfg
	values := make(map[string]northbound.Value, len(s.values))
	for k, v := range s.values {
		values[k] = v
	}
	s.mu.Unlock()

	progs, err := all(ctx, func(ctx context.Context, p client.Page) ([]oadr.Program, error) {
		return s.bl.Programs(ctx, client.ProgramQuery{Page: p})
	})
	if err != nil {
		return fmt.Errorf("the VTN's programs: %w", err)
	}
	byName := map[string]oadr.Program{}
	for _, p := range progs {
		byName[p.Name] = p
	}
	var errs []error
	want := map[string]bool{}
	events := 0
	for _, pc := range cfg.Programs {
		want[pc.Name] = true
		p, err := s.program(ctx, pc, byName)
		if err != nil {
			errs = append(errs, fmt.Errorf("program %q: %w", pc.Name, err))
			continue
		}
		live, err := s.live(ctx, p, pc, values)
		if err != nil {
			errs = append(errs, fmt.Errorf("program %q: %w", pc.Name, err))
		}
		if live {
			events++
		}
	}
	for _, p := range progs {
		if ours(p) && !want[p.Name] {
			if _, err := s.bl.DeleteProgram(ctx, p.ID); err != nil && !errors.Is(err, oadr.ErrNotFound) {
				errs = append(errs, fmt.Errorf("program %q: %w", p.Name, err))
			}
		}
	}
	vens, err := s.vens(ctx, cfg)
	if err != nil {
		errs = append(errs, err)
	}
	s.mu.Lock()
	s.count.programs, s.count.events, s.count.vens = len(want), events, vens
	s.mu.Unlock()
	return errors.Join(errs...)
}

// program makes or updates one of the gateway's programs.
func (s *Server) program(ctx context.Context, pc Program, byName map[string]oadr.Program) (oadr.Program, error) {
	p := oadr.Program{Name: pc.Name, Targets: pc.Targets, Attributes: []oadr.ValuesMap{{Type: marker, Values: []oadr.Value{oadr.Bool(true)}}}}
	for _, d := range pc.Payloads {
		p.PayloadDescriptors = append(p.PayloadDescriptors, oadr.EventPayloadDescriptor{PayloadType: d.Type, Units: d.Units, Currency: d.Currency})
	}
	have, ok := byName[pc.Name]
	if !ok {
		return s.bl.CreateProgram(ctx, p)
	}
	if !ours(have) {
		return have, fmt.Errorf("a Business Logic client published a program of that name")
	}
	if slices.Equal(have.Targets, p.Targets) && fmt.Sprint(have.PayloadDescriptors) == fmt.Sprint(p.PayloadDescriptors) {
		return have, nil
	}
	p.ID = have.ID
	return s.bl.UpdateProgram(ctx, p)
}

var forever, _ = oadr.ParseDuration("P9999Y")

// live keeps a program's live event: one interval, from when its values last changed and without end, holding each
// payload whose tag has a good value. No such value: no event. It says whether the program has one.
func (s *Server) live(ctx context.Context, p oadr.Program, pc Program, values map[string]northbound.Value) (bool, error) {
	var payloads []oadr.ValuesMap
	for _, d := range pc.Payloads {
		v, ok := values[d.TagID]
		if pv, good := payloadValue(v, ok); good {
			payloads = append(payloads, oadr.ValuesMap{Type: d.Type, Values: []oadr.Value{pv}})
		}
	}
	events, err := all(ctx, func(ctx context.Context, pg client.Page) ([]oadr.Event, error) {
		return s.bl.Events(ctx, client.EventQuery{ProgramID: p.ID, Page: pg})
	})
	if err != nil {
		return false, err
	}
	var have *oadr.Event
	for i := range events {
		if events[i].Name == liveEvent {
			have = &events[i]
		}
	}
	if len(payloads) == 0 {
		if have != nil {
			_, err := s.bl.DeleteEvent(ctx, have.ID)
			return false, err
		}
		return false, nil
	}
	if have != nil && len(have.Intervals) == 1 && fmt.Sprint(have.Intervals[0].Payloads) == fmt.Sprint(payloads) &&
		slices.Equal(have.Targets, pc.Targets) && fmt.Sprint(have.Priority) == fmt.Sprint(pc.Priority) {
		return true, nil
	}
	now := time.Now().UTC().Truncate(time.Second)
	e := oadr.Event{ProgramID: p.ID, Name: liveEvent, Targets: pc.Targets, Priority: pc.Priority,
		IntervalPeriod: &oadr.IntervalPeriod{Start: &now, Duration: &forever},
		Intervals:      []oadr.Interval{{ID: 0, Payloads: payloads}}}
	for _, r := range pc.Reports {
		if !slices.ContainsFunc(e.ReportDescriptors, func(d oadr.ReportDescriptor) bool { return d.PayloadType == r.Type }) {
			e.ReportDescriptors = append(e.ReportDescriptors, oadr.NewReportDescriptor(r.Type))
		}
	}
	if have == nil {
		_, err = s.bl.CreateEvent(ctx, e)
	} else {
		e.ID = have.ID
		_, err = s.bl.UpdateEvent(ctx, e)
	}
	return err == nil, err
}

// vens makes a VEN object for each VEN client the card names, with its targets: what a VEN may see follows them.
func (s *Server) vens(ctx context.Context, cfg Config) (int, error) {
	have, err := all(ctx, func(ctx context.Context, pg client.Page) ([]oadr.VEN, error) {
		return s.bl.VENs(ctx, client.VENQuery{Page: pg})
	})
	if err != nil {
		return 0, fmt.Errorf("the VTN's VENs: %w", err)
	}
	byName := map[string]oadr.VEN{}
	for _, v := range have {
		byName[v.Name] = v
	}
	var errs []error
	for _, c := range cfg.Clients {
		if c.Role == "bl" || c.VenName == "" {
			continue
		}
		v, ok := byName[c.VenName]
		switch {
		case !ok:
			_, err = s.bl.CreateVEN(ctx, oadr.VEN{Name: c.VenName, ClientID: c.ID, Targets: c.Targets})
		case !slices.Equal(v.Targets, c.Targets):
			v.Targets = c.Targets
			_, err = s.bl.UpdateVEN(ctx, v)
		default:
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("VEN %q: %w", c.VenName, err))
		}
	}
	return len(have), errors.Join(errs...)
}

// reports writes the values of the reports VENs sent to the tags the card names: the latest of each, once.
func (s *Server) reports(ctx context.Context) error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	progs, err := all(ctx, func(ctx context.Context, p client.Page) ([]oadr.Program, error) {
		return s.bl.Programs(ctx, client.ProgramQuery{Page: p})
	})
	if err != nil {
		return err
	}
	ids := map[string]string{}
	for _, p := range progs {
		ids[p.Name] = p.ID
	}
	reps, err := all(ctx, func(ctx context.Context, p client.Page) ([]oadr.Report, error) {
		return s.bl.Reports(ctx, client.ReportQuery{Page: p})
	})
	if err != nil {
		return err
	}
	events, err := all(ctx, func(ctx context.Context, p client.Page) ([]oadr.Event, error) {
		return s.bl.Events(ctx, client.EventQuery{Page: p})
	})
	if err != nil {
		return err
	}
	programOf := map[string]string{}
	for _, e := range events {
		programOf[e.ID] = e.ProgramID
	}
	s.mu.Lock()
	s.count.reports = len(reps)
	s.mu.Unlock()
	var errs []error
	for _, pc := range cfg.Programs {
		for _, rm := range pc.Reports {
			v, from, ok := latest(reps, programOf, ids[pc.Name], rm)
			if !ok {
				continue
			}
			text := fmt.Sprint(v)
			s.mu.Lock()
			same := s.written[rm.TagID] == text
			s.mu.Unlock()
			if same {
				continue
			}
			if err := s.core.Write(ctx, rm.TagID, v, from); err != nil {
				errs = append(errs, fmt.Errorf("the %s report of %q to its tag: %w", rm.Type, pc.Name, err))
				continue
			}
			s.mu.Lock()
			s.written[rm.TagID] = text
			s.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

// latest is the newest value a report of the program holds for this map, and the VEN that sent it.
func latest(reps []oadr.Report, programOf map[string]string, programID string, rm Report) (any, string, bool) {
	resource := rm.Resource
	if resource == "" {
		resource = oadr.AggregatedReport
	}
	var best any
	var at time.Time
	from, found := "", false
	for _, r := range reps {
		if programID == "" || (r.ProgramID != programID && programOf[r.EventID] != programID) || rm.Ven != "" && r.ClientName != rm.Ven {
			continue
		}
		for _, res := range r.Resources {
			if res.ResourceName != resource {
				continue
			}
			for _, iv := range res.Intervals {
				when := r.Modified
				if iv.IntervalPeriod != nil && iv.IntervalPeriod.Start != nil {
					when = *iv.IntervalPeriod.Start
				}
				for _, pl := range iv.Payloads {
					if pl.Type != rm.Type || len(pl.Values) == 0 || found && when.Before(at) {
						continue
					}
					best, at, from, found = plain(pl.Values[0]), when, r.ClientName, true
				}
			}
		}
	}
	return best, from, found
}

func plain(v oadr.Value) any {
	switch v.Kind() {
	case oadr.KindNumber:
		n, _ := v.Number()
		return n
	case oadr.KindBool:
		b, _ := v.Bool()
		return b
	case oadr.KindPoint:
		p, _ := v.Point()
		return strconv.FormatFloat(p.X, 'g', -1, 64) + "," + strconv.FormatFloat(p.Y, 'g', -1, 64)
	}
	t, _ := v.Text()
	return t
}
