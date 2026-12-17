// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/ieee20305"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/csipaus"
	"github.com/otfabric/go-ieee20305/security"
	"github.com/otfabric/go-ieee20305/server"
)

// The top-level lists, linked from DeviceCapability, and each kind's list (of every device's FunctionSetAssignments).
var roots = []struct{ resource, href string }{
	{"DERProgramList", "/derp"}, {"DemandResponseProgramList", "/dr"}, {"TariffProfileList", "/tp"},
	{"MessagingProgramList", "/msg"}, {"MirrorUsagePointList", "/mup"}, {"ResponseSetList", "/rsps"},
}

var kinds = map[string]struct{ list, root, link string }{
	"der":       {"DERProgramList", "/derp", "DERProgramListLink"},
	"drlc":      {"DemandResponseProgramList", "/dr", "DemandResponseProgramListLink"},
	"pricing":   {"TariffProfileList", "/tp", "TariffProfileListLink"},
	"messaging": {"MessagingProgramList", "/msg", "MessagingProgramListLink"},
}

// lead is how long before a live event ends the next one is published (starting when it ends).
const lead = 5 * time.Second

// state is what the server has published, to change only what changed.
type state struct {
	ready    bool
	replyTo  string
	devices  map[string]*devState
	programs map[string]*progState
}

type devState struct {
	pin        uint32
	aggregator bool
	fsa        string
	lists      map[string]string // kind → the list of its FunctionSetAssignments
}

type progState struct {
	kind, href, doc string
	events          string // the list its events are created in
	defaults        string // the default control as published
	live            string // the live event, its values and its end
	liveKey         string
	liveEnd         time.Time
	controls        map[string]string // scheduled control → href
	rc              string            // pricing: its rate component
}

func newState() *state {
	return &state{devices: map[string]*devState{}, programs: map[string]*progState{}}
}

func (st *state) events() int {
	n := 0
	for _, p := range st.programs {
		if p.live != "" {
			n++
		}
		n += len(p.controls)
	}
	return n
}

func mrid(parts ...string) sep.MRIDType {
	h := sha256.Sum256([]byte(strings.Join(parts, "/")))
	return sep.MRIDType(h[:16])
}

func str32(s string) *sep.String32 {
	if len(s) > 32 {
		s = s[:32]
	}
	v := sep.String32(s)
	return &v
}

// link is the href of a document's link field <name>Link, or "".
func link(doc any, name string) string {
	v := reflect.ValueOf(doc)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	f := v.FieldByName(name + "Link")
	for f.IsValid() && f.Kind() == reflect.Pointer {
		if f.IsNil() {
			return ""
		}
		f = f.Elem()
	}
	if !f.IsValid() || f.Kind() != reflect.Struct {
		return ""
	}
	if h := f.FieldByName("Href"); h.IsValid() && h.Kind() == reflect.String {
		return h.String()
	}
	return ""
}

// sync publishes the config and the values as they are now.
func (s *Server) sync(ctx context.Context) error {
	s.mu.Lock()
	cfg := s.cfg
	values := make(map[string]northbound.Value, len(s.values))
	for k, v := range s.values {
		values[k] = v
	}
	s.mu.Unlock()
	a := s.srv.Admin()
	st := s.state
	if !st.ready {
		for _, r := range roots {
			if err := a.Root(ctx, r.resource, r.href, a.Document(r.resource)); err != nil {
				return err
			}
		}
		rs, err := a.Create(ctx, "/rsps", &sep.ResponseSet{}, "")
		if err != nil {
			return err
		}
		st.replyTo, st.ready = rs+"/rsp", true
	}
	var errs []error
	if err := s.syncPrograms(ctx, cfg, values); err != nil {
		errs = append(errs, err)
	}
	if err := s.syncDevices(ctx, cfg); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// syncDevices provisions the listed devices (registered with their PIN, a DER, every program), and removes the rest.
func (s *Server) syncDevices(ctx context.Context, cfg Config) error {
	a := s.srv.Admin()
	st := s.state
	want := map[string]Device{}
	for _, d := range cfg.Devices {
		want[strings.ToUpper(d.LFDI)] = d
	}
	for id := range st.devices {
		if _, ok := want[id]; !ok {
			lfdi, err := security.ParseLFDI(id)
			if err == nil {
				err = a.RemoveDevice(ctx, lfdi)
			}
			if err != nil {
				return fmt.Errorf("removing device %s: %w", id, err)
			}
			delete(st.devices, id)
		}
	}
	for id, d := range want {
		lfdi, err := security.ParseLFDI(id)
		if err != nil {
			return fmt.Errorf("device %q: %w", d.Name, err)
		}
		ds := st.devices[id]
		if ds != nil && ds.aggregator != d.Aggregator {
			if err := a.RemoveDevice(ctx, lfdi); err != nil {
				return err
			}
			delete(st.devices, id)
			ds = nil
		}
		if ds == nil {
			role := server.RoleDevice
			if d.Aggregator {
				role = server.RoleAggregator
			}
			ed, err := a.ProvisionDevice(ctx, server.DeviceSpec{LFDI: lfdi, Edition: edition(cfg), Role: role, Register: true, PIN: d.PIN})
			if err != nil {
				return fmt.Errorf("provisioning %s: %w", d.Name, err)
			}
			if _, err := a.Create(ctx, ed+"/der", &sep.DER{}, id); err != nil {
				return err
			}
			fsa := &sep.FunctionSetAssignments{}
			fsa.MRID = mrid(id, "fsa")
			fsa.Description = str32("ModBee gateway")
			ds = &devState{pin: d.PIN, aggregator: d.Aggregator, lists: map[string]string{}}
			if ds.fsa, err = a.AssignFSA(ctx, lfdi, fsa); err != nil {
				return err
			}
			for kind, k := range kinds {
				href := ds.fsa + k.root
				if err := a.NewList(ctx, k.list, href, ds.fsa, k.link, id); err != nil {
					return err
				}
				ds.lists[kind] = href
			}
			for _, p := range s.state.programs {
				if err := a.AddMember(ctx, ds.lists[p.kind], p.href); err != nil {
					return err
				}
			}
			st.devices[id] = ds
			s.log.Info("device provisioned", "device", d.Name, "lfdi", id, "sfdi", lfdi.SFDI().String())
		} else if ds.pin != d.PIN {
			if err := a.Register(ctx, lfdi, d.PIN); err != nil {
				return err
			}
			ds.pin = d.PIN
		}
	}
	return nil
}

func programKey(p Program) string { return p.Kind + "/" + p.Name }

// syncPrograms publishes each program, its default control, its live event and its scheduled controls.
func (s *Server) syncPrograms(ctx context.Context, cfg Config, values map[string]northbound.Value) error {
	a := s.srv.Admin()
	st := s.state
	want := map[string]Program{}
	for _, p := range cfg.Programs {
		if _, ok := kinds[p.Kind]; ok {
			want[programKey(p)] = p
		}
	}
	for key, ps := range st.programs {
		if _, ok := want[key]; !ok {
			if err := a.Delete(ctx, ps.href); err != nil {
				return fmt.Errorf("removing program %s: %w", key, err)
			}
			delete(st.programs, key)
		}
	}
	var errs []error
	for key, p := range want {
		ps := st.programs[key]
		doc := fingerprint(p.Primacy, p.Currency, p.PriceMultiplier)
		if ps == nil {
			var err error
			if ps, err = s.newProgram(ctx, cfg, p); err != nil {
				errs = append(errs, fmt.Errorf("program %s: %w", p.Name, err))
				continue
			}
			ps.doc = doc
			st.programs[key] = ps
			for _, d := range st.devices {
				if err := a.AddMember(ctx, d.lists[p.Kind], ps.href); err != nil {
					return err
				}
			}
		} else if ps.doc != doc {
			if err := s.updateProgram(ctx, p, ps); err != nil {
				errs = append(errs, fmt.Errorf("program %s: %w", p.Name, err))
				continue
			}
			ps.doc = doc
		}
		if err := s.publishProgram(ctx, cfg, p, ps, values); err != nil {
			errs = append(errs, fmt.Errorf("program %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

func fingerprint(v ...any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// newProgram creates a program in its top-level list.
func (s *Server) newProgram(ctx context.Context, cfg Config, p Program) (*progState, error) {
	a := s.srv.Admin()
	primacy := sep.PrimacyType(p.Primacy)
	id := mrid("program", p.Kind, p.Name)
	ps := &progState{kind: p.Kind, controls: map[string]string{}}
	var doc any
	switch p.Kind {
	case "der":
		d := &sep.DERProgram{Primacy: primacy}
		d.MRID, d.Description = id, str32(p.Name)
		doc = d
	case "drlc":
		d := &sep.DemandResponseProgram{Primacy: primacy}
		d.MRID, d.Description = id, str32(p.Name)
		doc = d
	case "messaging":
		d := &sep.MessagingProgram{Primacy: primacy, Locale: "en"}
		d.MRID, d.Description = id, str32(p.Name)
		doc = d
	case "pricing":
		tp := &sep.TariffProfile{Primacy: primacy}
		tp.MRID, tp.Description = id, str32(p.Name)
		cur, mult := sep.CurrencyCode(p.Currency), sep.PowerOfTenMultiplierType(p.PriceMultiplier)
		tp.Currency, tp.PricePowerOfTenMultiplier = &cur, &mult
		doc = tp
		if cfg.Profile == "csip-aus" {
			doc = &csipaus.TariffProfile{TariffProfile: *tp}
		}
	}
	href, err := a.Create(ctx, kinds[p.Kind].root, doc, "")
	if err != nil {
		return nil, err
	}
	ps.href = href
	n, err := a.Get(ctx, href)
	if err != nil {
		return nil, err
	}
	switch p.Kind {
	case "der":
		ps.events = link(n.Value, "DERControlList")
	case "drlc":
		ps.events = link(n.Value, "EndDeviceControlList")
	case "messaging":
		ps.events = link(n.Value, "TextMessageList")
	case "pricing":
		rc := &sep.RateComponent{RoleFlags: sep.RoleFlagsType{0x00, 0x01}}
		rc.MRID, rc.Description = mrid("rate", p.Name), str32(p.Name)
		if ps.rc, err = a.Create(ctx, link(n.Value, "RateComponentList"), rc, ""); err != nil {
			return nil, err
		}
		dir := sep.FlowDirectionType(1)
		if err := a.Put(ctx, &server.Node{Href: ps.rc + "/rt", Resource: "ReadingType", Value: &sep.ReadingType{FlowDirection: &dir}}); err != nil {
			return nil, err
		}
		rn, err := a.Get(ctx, ps.rc)
		if err != nil {
			return nil, err
		}
		rn.Value.(*sep.RateComponent).ReadingTypeLink.Href = ps.rc + "/rt"
		if err := a.Put(ctx, rn); err != nil {
			return nil, err
		}
		ps.events = link(rn.Value, "TimeTariffIntervalList")
	}
	if ps.events == "" {
		return nil, fmt.Errorf("the server made no event list for the %s program", p.Kind)
	}
	return ps, nil
}

// updateProgram changes a program's own elements (primacy, currency, price multiplier).
func (s *Server) updateProgram(ctx context.Context, p Program, ps *progState) error {
	a := s.srv.Admin()
	n, err := a.Get(ctx, ps.href)
	if err != nil {
		return err
	}
	primacy := sep.PrimacyType(p.Primacy)
	switch d := n.Value.(type) {
	case *sep.DERProgram:
		d.Primacy = primacy
	case *sep.DemandResponseProgram:
		d.Primacy = primacy
	case *sep.MessagingProgram:
		d.Primacy = primacy
	case *sep.TariffProfile:
		cur, mult := sep.CurrencyCode(p.Currency), sep.PowerOfTenMultiplierType(p.PriceMultiplier)
		d.Primacy, d.Currency, d.PricePowerOfTenMultiplier = primacy, &cur, &mult
	case *csipaus.TariffProfile:
		cur, mult := sep.CurrencyCode(p.Currency), sep.PowerOfTenMultiplierType(p.PriceMultiplier)
		d.Primacy, d.Currency, d.PricePowerOfTenMultiplier = primacy, &cur, &mult
	}
	n.Modified = time.Time{}
	return a.Put(ctx, n)
}

// good is a value a program may publish: present, of Good quality.
func good(v northbound.Value, ok bool) bool { return ok && (v.Q == 0 || v.Q == 192) && v.V != nil }

// resolved is a program's values by element: the tag's (when Good) or the fixed one; all is false when one is not.
func resolved(rows []Value, values map[string]northbound.Value, prefix string) (map[string]any, bool) {
	out := map[string]any{}
	all := true
	for _, r := range rows {
		if strings.HasPrefix(r.Element, "default/") != (prefix == "default/") {
			continue
		}
		name := strings.TrimPrefix(r.Element, prefix)
		if r.TagID == "" {
			if r.Fixed != nil {
				out[name] = r.Fixed
			}
			continue
		}
		v, ok := values[r.TagID]
		if !good(v, ok) {
			all = false
			continue
		}
		out[name] = v.V
	}
	return out, all
}

// publishProgram serves a program's default control, its live event and its scheduled controls as they are now.
func (s *Server) publishProgram(ctx context.Context, cfg Config, p Program, ps *progState, values map[string]northbound.Value) error {
	a := s.srv.Admin()
	now := time.Now()
	var errs []error
	if p.Kind == "der" {
		dv, _ := resolved(p.Values, values, "default/")
		if key := fingerprint(dv); len(dv) > 0 && key != ps.defaults {
			if err := s.putDefault(ctx, cfg, p, ps, dv, now); err != nil {
				errs = append(errs, err)
			} else {
				ps.defaults = key
			}
		}
		if err := s.scheduled(ctx, cfg, p, ps, now); err != nil {
			errs = append(errs, err)
		}
	}
	lv, all := resolved(p.Values, values, "")
	key := fingerprint(lv)
	switch {
	case len(lv) == 0 || !all:
		// A value that is not Good: no live event (the one published ends now).
		if ps.live != "" {
			if err := a.CancelEvent(ctx, ps.live, false); err != nil && !errors.Is(err, sep.ErrNotFound) {
				errs = append(errs, err)
			}
			ps.live, ps.liveKey = "", ""
		}
	case key != ps.liveKey:
		prev := ps.live
		href, end, err := s.liveEvent(ctx, cfg, p, ps, lv, now, now)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if prev != "" {
			if err := a.CancelEvent(ctx, prev, false); err != nil && !errors.Is(err, sep.ErrNotFound) {
				errs = append(errs, err)
			}
		}
		ps.live, ps.liveKey, ps.liveEnd = href, key, end
	case now.Add(lead).After(ps.liveEnd):
		// The live event is about to end: the next one, with the same values, starts when it ends.
		href, end, err := s.liveEvent(ctx, cfg, p, ps, lv, now, ps.liveEnd)
		if err != nil {
			errs = append(errs, err)
			break
		}
		ps.live, ps.liveEnd = href, end
	}
	return errors.Join(errs...)
}

func duration(p Program) int {
	if p.Duration > 0 {
		return p.Duration
	}
	return 3600
}

// liveEvent creates a program's live event with these values, from start for the program's duration.
func (s *Server) liveEvent(ctx context.Context, cfg Config, p Program, ps *progState, vals map[string]any, now, start time.Time) (string, time.Time, error) {
	a := s.srv.Admin()
	d := duration(p)
	ev := sep.Event{CreationTime: sep.TimeType(now.Unix()), Interval: sep.DateTimeInterval{Start: sep.TimeType(start.Unix()), Duration: sep.UInt32(d)}}
	ev.MRID = mrid("live", p.Kind, p.Name, fmt.Sprint(now.UnixNano()))
	ev.Description = str32(p.Name)
	replyTo, flags := s.state.replyTo, sep.HexBinary8{0x03}
	ev.ReplyTo, ev.ResponseRequired = &replyTo, &flags
	var doc any
	switch p.Kind {
	case "der":
		c := &csipaus.DERControl{}
		c.RandomizableEvent = sep.RandomizableEvent{Event: ev}
		if err := setAll(&c.DERControlBase, vals, now); err != nil {
			return "", time.Time{}, err
		}
		doc = derControl(c, cfg)
	case "drlc":
		c := &sep.EndDeviceControl{RandomizableEvent: sep.RandomizableEvent{Event: ev}, DeviceCategory: sep.DeviceCategoryType{0xFF, 0xFF, 0xFF, 0xFF}}
		if err := setAll(c, vals, now); err != nil {
			return "", time.Time{}, err
		}
		doc = c
	case "messaging":
		m := &sep.TextMessage{Event: ev}
		if err := setAll(m, vals, now); err != nil {
			return "", time.Time{}, err
		}
		doc = m
	case "pricing":
		tti := &sep.TimeTariffInterval{RandomizableEvent: sep.RandomizableEvent{Event: ev}, TouTier: 1}
		price, hasPrice := vals["price"]
		rest := map[string]any{}
		for k, v := range vals {
			if k != "price" {
				rest[k] = v
			}
		}
		if err := setAll(tti, rest, now); err != nil {
			return "", time.Time{}, err
		}
		doc = tti
		if cfg.Profile == "csip-aus" {
			doc = &csipaus.TimeTariffInterval{TimeTariffInterval: *tti, RateComponentLink: sep.RateComponentLink{Link: sep.Link{Href: ps.rc}}}
		}
		href, err := a.Create(ctx, ps.events, doc, "")
		if err != nil {
			return "", time.Time{}, err
		}
		if hasPrice {
			cti := &sep.ConsumptionTariffInterval{ConsumptionBlock: 1}
			if err := ieee20305.SetElement(cti, "price", price, now); err != nil {
				return "", time.Time{}, fmt.Errorf("price: %w", err)
			}
			n, err := a.Get(ctx, href)
			if err != nil {
				return "", time.Time{}, err
			}
			if _, err := a.Create(ctx, link(n.Value, "ConsumptionTariffIntervalList"), cti, ""); err != nil {
				return "", time.Time{}, err
			}
		}
		return href, start.Add(time.Duration(d) * time.Second), nil
	}
	href, err := a.Create(ctx, ps.events, doc, "")
	return href, start.Add(time.Duration(d) * time.Second), err
}

// setAll writes each value into its element of doc (a path: dutyCycle/normalValue).
func setAll(doc any, vals map[string]any, now time.Time) error {
	for k, v := range vals {
		if err := ieee20305.SetElementPath(doc, k, v, now); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

// derControl and defaultControl are the documents served: those of CSIP-AUS under its profile.
func derControl(c *csipaus.DERControl, cfg Config) any {
	if cfg.Profile == "csip-aus" {
		return c
	}
	return &sep.DERControl{RandomizableEvent: c.RandomizableEvent, DERControlBase: c.DERControlBase.DERControlBase}
}

func (s *Server) putDefault(ctx context.Context, cfg Config, p Program, ps *progState, vals map[string]any, now time.Time) error {
	a := s.srv.Admin()
	d := &csipaus.DefaultDERControl{}
	d.MRID, d.Description = mrid("default", p.Name, fmt.Sprint(now.UnixNano())), str32(p.Name)
	if err := setAll(&d.DERControlBase, vals, now); err != nil {
		return err
	}
	var doc any = d
	if cfg.Profile != "csip-aus" {
		doc = &sep.DefaultDERControl{RespondableSubscribableIdentifiedObject: d.RespondableSubscribableIdentifiedObject, DERControlBase: d.DERControlBase.DERControlBase}
	}
	n, err := a.Get(ctx, ps.href)
	if err != nil {
		return err
	}
	href := link(n.Value, "DefaultDERControl")
	if href == "" {
		href = ps.href + "/dderc"
	}
	return a.Put(ctx, &server.Node{Href: href, Resource: "DefaultDERControl", Value: doc, Parent: ps.href})
}

// scheduled publishes the DER controls the card schedules, and cancels those it does not schedule now.
func (s *Server) scheduled(ctx context.Context, cfg Config, p Program, ps *progState, now time.Time) error {
	a := s.srv.Admin()
	want := map[string]Control{}
	for _, c := range p.Controls {
		want[fingerprint(c)] = c
	}
	for key, href := range ps.controls {
		if _, ok := want[key]; !ok {
			if err := a.CancelEvent(ctx, href, false); err != nil && !errors.Is(err, sep.ErrNotFound) {
				return err
			}
			delete(ps.controls, key)
		}
	}
	for key, c := range want {
		if _, ok := ps.controls[key]; ok {
			continue
		}
		start := now
		if c.Start > 0 {
			start = time.Unix(c.Start, 0)
		}
		dc := &csipaus.DERControl{}
		dc.CreationTime = sep.TimeType(now.Unix())
		dc.Interval = sep.DateTimeInterval{Start: sep.TimeType(start.Unix()), Duration: sep.UInt32(max(c.Duration, 1))}
		dc.MRID, dc.Description = mrid("control", p.Name, key), str32(c.Description)
		replyTo, flags := s.state.replyTo, sep.HexBinary8{0x03}
		dc.ReplyTo, dc.ResponseRequired = &replyTo, &flags
		vals := map[string]any{}
		for _, v := range c.Values {
			vals[v.Element] = v.Fixed
		}
		if err := setAll(&dc.DERControlBase, vals, now); err != nil {
			return fmt.Errorf("control %q: %w", c.Description, err)
		}
		href, err := a.Create(ctx, ps.events, derControl(dc, cfg), "")
		if err != nil {
			return fmt.Errorf("control %q: %w", c.Description, err)
		}
		ps.controls[key] = href
	}
	return nil
}
