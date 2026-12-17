// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec"
	"github.com/otfabric/go-sunspec/registry"
)

// SunSpec is the gateway as a SunSpec device on a unit id of its own: the "SunS" marker at the base address, the common
// model (model 1, from the gateway's identity), then the models a person filled with tags, each point's value from its
// tag (or a fixed value: a scale factor, a rating), read by any SunSpec client. A client's write of a writable point
// goes through core's write path.
type SunSpec struct {
	UnitID      int  `json:"unitId"`
	BaseAddress int  `json:"baseAddress"`
	InputRegs   bool `json:"inputRegisters"`
	// Common is model 1: manufacturer, model, options, version, serial number.
	Common SunSpecCommon  `json:"common"`
	Models []SunSpecModel `json:"models"`
}

// SunSpecCommon is what model 1 says of the device (its device address is the unit id).
type SunSpecCommon struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Options      string `json:"options"`
	Version      string `json:"version"`
	SerialNumber string `json:"serialNumber"`
}

// SunSpecModel is one model of the device's chain and its points.
type SunSpecModel struct {
	ID     int            `json:"id"`
	Points []SunSpecPoint `json:"points"`
}

// SunSpecPoint is a point of a model, by name or by its path in a repeating group ("module[2].DCW", counted from 1):
// a tag's value (TagID), or a fixed value (Value) when it has no tag.
type SunSpecPoint struct {
	Point    string   `json:"point"`
	TagID    string   `json:"tagId"`
	Value    *float64 `json:"value"`
	Writable bool     `json:"writable"`
	Path     string   `json:"path"`
}

// ssPoint is a point ready to serve: its model's place in the chain and the path to it.
type ssPoint struct {
	*SunSpecPoint
	model int // index in the chain (0 is model 1)
	steps []ssStep
	name  string
	meta  *registry.PointMeta
}

type ssStep struct {
	group string
	index int // from 0
}

var pathPart = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\[([1-9][0-9]*)\]$`)

// ssCompiled is a SunSpec device ready to serve, and its layout (what makes the device again when it changes).
type ssCompiled struct {
	cfg    SunSpec
	points []*ssPoint
	byTag  map[string][]*ssPoint
	layout string
}

// compileSunSpec checks the device against the SunSpec models the gateway knows: each model known, each point in its
// model, a writable point one the model lets a client write, a fixed value only where there is no tag.
func compileSunSpec(c *SunSpec) (*ssCompiled, error) {
	if c.UnitID < 1 || c.UnitID > 247 {
		return nil, fmt.Errorf("SunSpec: unit id %d is not 1-247", c.UnitID)
	}
	switch c.BaseAddress {
	case 0, 40000, 50000:
	default:
		return nil, fmt.Errorf("SunSpec: the base address is 0, 40000 or 50000, not %d", c.BaseAddress)
	}
	out := &ssCompiled{cfg: *c, byTag: map[string][]*ssPoint{}}
	type groupKey struct {
		model int
		path  string
	}
	counts := map[groupKey]int{} // instances each repeating group needs
	for mi := range c.Models {
		m := &c.Models[mi]
		if m.ID == 1 {
			return nil, errors.New("SunSpec: the common model (1) is the gateway's own")
		}
		meta := registry.ByID(uint16(m.ID))
		if meta == nil || meta.Group == nil {
			return nil, fmt.Errorf("SunSpec: model %d is not one the gateway knows", m.ID)
		}
		seen := map[string]bool{}
		for pi := range m.Points {
			p := &m.Points[pi]
			sp, err := resolvePoint(meta, p)
			if err != nil {
				return nil, err
			}
			if seen[p.Point] {
				return nil, fmt.Errorf("SunSpec: model %d has %s twice", m.ID, p.Point)
			}
			seen[p.Point] = true
			sp.model = mi + 1
			out.points = append(out.points, sp)
			if p.TagID != "" {
				out.byTag[p.TagID] = append(out.byTag[p.TagID], sp)
			}
			prefix := ""
			for _, st := range sp.steps {
				prefix += st.group + "."
				k := groupKey{mi, prefix}
				counts[k] = max(counts[k], st.index+1)
			}
		}
	}
	type layout struct {
		U, B   int
		I      bool
		M      []int
		Groups map[string]int
	}
	l := layout{U: c.UnitID, B: c.BaseAddress, I: c.InputRegs, Groups: map[string]int{}}
	for _, m := range c.Models {
		l.M = append(l.M, m.ID)
	}
	for k, n := range counts {
		l.Groups[strconv.Itoa(k.model)+":"+k.path] = n
	}
	b, _ := json.Marshal(l)
	out.layout = string(b)
	return out, nil
}

// resolvePoint finds a point's place in its model: the groups on its path (each a repeating group, counted from 1)
// and the point there.
func resolvePoint(meta *registry.ModelMeta, p *SunSpecPoint) (*ssPoint, error) {
	parts := strings.Split(p.Point, ".")
	g := meta.Group
	sp := &ssPoint{SunSpecPoint: p}
	for _, part := range parts[:len(parts)-1] {
		mm := pathPart.FindStringSubmatch(part)
		if mm == nil {
			return nil, fmt.Errorf("SunSpec: %q in model %d: a group on the path is name[n], counted from 1", p.Point, meta.ID)
		}
		var next *registry.GroupMeta
		for i := range g.Groups {
			if g.Groups[i].Name == mm[1] {
				next = g.Groups[i]
			}
		}
		if next == nil {
			return nil, fmt.Errorf("SunSpec: model %d has no group %s", meta.ID, mm[1])
		}
		n, _ := strconv.Atoi(mm[2])
		sp.steps = append(sp.steps, ssStep{group: mm[1], index: n - 1})
		g = next
	}
	sp.name = parts[len(parts)-1]
	for i := range g.Points {
		if g.Points[i].Name == sp.name {
			sp.meta = &g.Points[i]
		}
	}
	switch {
	case sp.meta == nil:
		return nil, fmt.Errorf("SunSpec: model %d has no point %s", meta.ID, p.Point)
	case sp.name == "ID" || sp.name == "L":
		return nil, fmt.Errorf("SunSpec: %s of model %d is the model's header", sp.name, meta.ID)
	case p.Writable && sp.meta.Access != "RW":
		return nil, fmt.Errorf("SunSpec: %s of model %d is read only", p.Point, meta.ID)
	case p.Writable && p.TagID == "":
		return nil, fmt.Errorf("SunSpec: %s of model %d is written to a tag: it has none", p.Point, meta.ID)
	case p.TagID != "" && p.Value != nil:
		return nil, fmt.Errorf("SunSpec: %s of model %d has a tag and a fixed value", p.Point, meta.ID)
	}
	return sp, nil
}

// set puts a point's value in a model's values (nil: not implemented, SunSpec's "no value").
func (p *ssPoint) set(v *sunspec.Values, value any) {
	for _, st := range p.steps {
		if v.Groups == nil {
			v.Groups = map[string][]*sunspec.Values{}
		}
		for len(v.Groups[st.group]) <= st.index {
			v.Groups[st.group] = append(v.Groups[st.group], &sunspec.Values{})
		}
		v = v.Groups[st.group][st.index]
	}
	v.Set(p.name, value)
}

// ssValue is what a point serves for a tag's live value: the value when it is Good and fits, else not implemented.
func ssValue(p *ssPoint, v Value, ok bool) any {
	if !ok || !good(v.Q) {
		return nil
	}
	switch p.meta.Type {
	case "string":
		return fmt.Sprint(v.V)
	case "enum16", "enum32", "bitfield16", "bitfield32", "bitfield64", "uint16", "uint32", "uint64", "acc16", "acc32", "acc64", "count":
		f, isNum := num(v.V)
		if !isNum || f < 0 {
			return nil
		}
		return f
	}
	if b, isBool := v.V.(bool); isBool {
		if b {
			return 1.0
		}
		return 0.0
	}
	if f, isNum := num(v.V); isNum {
		return f
	}
	return nil
}

// newSunSpecDevice is the device as it is served: model 1 from the gateway's identity, each model's points from the
// values held.
func (s *Server) newSunSpecDevice(ss *ssCompiled, values map[string]Value) (*sunspec.Server, error) {
	c := ss.cfg.Common
	common := (&sunspec.Values{}).Set("Mn", c.Manufacturer).Set("Md", c.Model).Set("Opt", c.Options).Set("Vr", c.Version).
		Set("SN", c.SerialNumber).Set("DA", float64(ss.cfg.UnitID))
	models := []sunspec.ServerModel{{ID: 1, Values: common}}
	vals := make([]*sunspec.Values, len(ss.cfg.Models))
	for i := range vals {
		vals[i] = &sunspec.Values{}
	}
	for _, p := range ss.points {
		var v any
		if p.Value != nil {
			v = *p.Value
		} else {
			val, ok := values[p.TagID]
			v = ssValue(p, val, ok)
		}
		p.set(vals[p.model-1], v)
	}
	for i, m := range ss.cfg.Models {
		models = append(models, sunspec.ServerModel{ID: uint16(m.ID), Values: vals[i]})
	}
	regType := gomodbus.HoldingRegister
	if ss.cfg.InputRegs {
		regType = gomodbus.InputRegister
	}
	return sunspec.NewServer(&sunspec.ServerOptions{
		UnitID: uint8(ss.cfg.UnitID), BaseAddress: uint16(ss.cfg.BaseAddress), RegType: regType,
		OnWrite: func(ctx context.Context, w *sunspec.ServerWrite) error { return s.sunspecWrite(ctx, ss, w) },
	}, models...)
}

// sunspecWrite takes a client's write of SunSpec points through core's write path, each point to its tag; a point
// with no tag, or not writable here, refuses the whole write before anything is written.
func (s *Server) sunspecWrite(ctx context.Context, ss *ssCompiled, w *sunspec.ServerWrite) error {
	// While the write is decided its model takes no live change: go-sunspec refuses a write whose model changed
	// meanwhile, and the write's own read-back comes back as one. The changes held meanwhile are set just after.
	s.ssHold(w.ModelIndex, 1)
	defer s.ssHold(w.ModelIndex, -1)
	type one struct {
		p *ssPoint
		v any
	}
	var todo []one
	for _, dp := range w.Points {
		var hit *ssPoint
		for _, p := range ss.points {
			if p.model != w.ModelIndex || !p.Writable {
				continue
			}
			if at := w.Model.PointAt(p.Point); at != nil && at.RegisterOffset == dp.RegisterOffset {
				hit = p
				break
			}
		}
		if hit == nil {
			s.Fail("refused a SunSpec write of %s (model %d) from %s: not a writable point of the map", dp.Name, w.ModelID, hostOf(w.ClientAddr))
			return gomodbus.ErrIllegalDataAddress
		}
		v := dp.RawValue
		if dp.ScaledValue != nil {
			v = *dp.ScaledValue
		}
		todo = append(todo, one{hit, v})
	}
	client := hostOf(w.ClientAddr)
	for _, t := range todo {
		back, ex, err := s.w.Write(ctx, t.p.TagID, t.v, client)
		if err != nil || ex != 0 {
			if ex == 0 {
				ex = ExDeviceFailure
			}
			s.Fail("refused a SunSpec write of %v to %s from %s (0x%02X): %v", t.v, t.p.Path, client, ex, err)
			return exErr(ex)
		}
		if back != nil {
			s.mu.Lock()
			s.values[t.p.TagID] = *back
			s.mu.Unlock()
		}
		s.log("%s wrote %v to %s (SunSpec %d %s)", client, t.v, t.p.Path, w.ModelID, t.p.Point)
	}
	return nil
}

// refreshSunSpec sets the points of the tags whose values changed.
func (s *Server) refreshSunSpec(changed []string) {
	s.mu.Lock()
	ss, dev := s.ssCfg, s.ss
	if ss == nil || dev == nil {
		s.mu.Unlock()
		return
	}
	byModel := map[int][]func(*sunspec.Values){}
	for _, id := range changed {
		val, ok := s.values[id]
		for _, p := range ss.byTag[id] {
			if s.ssWriting[p.model] > 0 {
				s.ssHeld[id] = true
				continue
			}
			v := ssValue(p, val, ok && !s.stale)
			byModel[p.model] = append(byModel[p.model], func(vs *sunspec.Values) { p.set(vs, v) })
		}
	}
	s.mu.Unlock()
	for model, sets := range byModel {
		if err := dev.Update(model, func(v *sunspec.Values) error {
			for _, f := range sets {
				f(v)
			}
			return nil
		}); err != nil {
			s.Fail("SunSpec model %d: %v", ss.cfg.Models[model-1].ID, err)
		}
	}
}

// CatalogModel is a SunSpec model as a person picks it on the card: its number and name, and its points (a point of
// a repeating group named with its first instance, "module[1].DCA").
type CatalogModel struct {
	ID     int            `json:"id"`
	Label  string         `json:"label"`
	Points []CatalogPoint `json:"points"`
}

// CatalogPoint is a point of a catalog model.
type CatalogPoint struct {
	Point    string `json:"point"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Units    string `json:"units,omitempty"`
	Writable bool   `json:"writable"`
	// ScaleFactor names the point's scale factor point, when it has one.
	ScaleFactor string `json:"scaleFactor,omitempty"`
}

// Catalog is every SunSpec model the gateway knows but the common model (the gateway's own), by number.
func Catalog() []CatalogModel {
	var out []CatalogModel
	for id, m := range registry.All() {
		if id == 1 || m.Group == nil {
			continue
		}
		cm := CatalogModel{ID: int(id), Label: m.Label}
		var walk func(g *registry.GroupMeta, prefix string)
		walk = func(g *registry.GroupMeta, prefix string) {
			for _, p := range g.Points {
				if prefix == "" && (p.Name == "ID" || p.Name == "L") {
					continue
				}
				label := p.Label
				if label == "" {
					label = p.Name
				}
				sf := ""
				if !p.SFIsLiteral {
					sf = p.SF
				}
				cm.Points = append(cm.Points, CatalogPoint{Point: prefix + p.Name, Label: label, Type: p.Type, Units: p.Units, Writable: p.Access == "RW", ScaleFactor: sf})
			}
			for _, sub := range g.Groups {
				walk(sub, prefix+sub.Name+"[1].")
			}
		}
		walk(m.Group, "")
		out = append(out, cm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ssHold counts a write being decided on a model of the SunSpec device; when the last one ends, the changes held for
// the device meanwhile are set a moment later, once go-sunspec has stored the write.
func (s *Server) ssHold(model, d int) {
	s.mu.Lock()
	s.ssWriting[model] += d
	var ids []string
	if d < 0 && s.ssWriting[model] == 0 {
		for id := range s.ssHeld {
			ids = append(ids, id)
		}
		clear(s.ssHeld)
	}
	s.mu.Unlock()
	if len(ids) > 0 {
		time.AfterFunc(20*time.Millisecond, func() { s.refreshSunSpec(ids) })
	}
}
