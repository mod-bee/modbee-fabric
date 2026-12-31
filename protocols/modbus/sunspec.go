// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec"
	"github.com/otfabric/go-sunspec/registry"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// SunSpec is a mode of a Modbus connection: a SunSpec device (an inverter, a meter, a battery, a DER) lays its
// registers out as a chain of numbered models, found from the "SunS" marker at its base address, and a point is named
// by its model and point name instead of its register: `sunspec:103:W` (model 103, point W), `sunspec:160:module[2].DCW`
// (point DCW of the second module of model 160), `sunspec:160/2:module[1].DCW` (the second instance of model 160),
// `sunspec:704:PFWInj.PF` (a group that occurs once), `sunspec:103` (the whole model, as json), `sunspec:160:module`
// (every module, as json). otfabric's go-sunspec finds the chain, reads whole models and decodes them: scale factors
// applied, enumerations and bit fields as numbers whose words are the tag's value texts, not-implemented values bad.
const SunSpec Table = "sunspec"

// sunspecSegment is one group or point name of a point path, a group with its instance (from 1) in brackets.
const sunspecSegment = `[A-Za-z_][A-Za-z0-9_-]*(?:\[[1-9]\d{0,4}\])?`

var sunspecForm = regexp.MustCompile(`^` + unitPrefix + `sunspec:([1-9]\d{0,4})(?:/([1-9]\d{0,2}))?(?::(` + sunspecSegment + `(?:\.` + sunspecSegment + `)*))?$`)

// sunspecIndex reads the instance numbers of a point path's groups.
var sunspecIndex = regexp.MustCompile(`\[(\d+)\]`)

// parseSunSpec reads a SunSpec address (the unit prefix already matched by the caller's form).
func parseSunSpec(s string) (Address, bool, error) {
	m := sunspecForm.FindStringSubmatch(s)
	if m == nil {
		return Address{}, false, nil
	}
	a := Address{Unit: -1, Table: SunSpec, Instance: 1, Name: m[4]}
	if m[1] != "" {
		a.Unit, _ = strconv.Atoi(m[1])
	}
	a.Number, _ = strconv.Atoi(m[2])
	if a.Number > 65534 {
		return Address{}, true, fmt.Errorf("%s: a SunSpec model is 1 to 65534", s)
	}
	if m[3] != "" {
		a.Instance, _ = strconv.Atoi(m[3])
	}
	for _, x := range sunspecIndex.FindAllStringSubmatch(m[4], -1) {
		if n, _ := strconv.Atoi(x[1]); n > 65535 {
			return Address{}, true, fmt.Errorf("%s: a group's instance is 1 to 65535", s)
		}
	}
	return a, true, nil
}

// sunspecString writes a SunSpec address back (unit prefix included).
func sunspecString(prefix string, a Address) string {
	s := fmt.Sprintf("%ssunspec:%d", prefix, a.Number)
	if a.Instance > 1 {
		s += "/" + strconv.Itoa(a.Instance)
	}
	if a.Name != "" {
		s += ":" + a.Name
	}
	return s
}

// sunspecStep is one group of a point path: its name and instance (0: the path names every instance).
type sunspecStep struct {
	group string
	index int
}

// splitPath splits a point path into its groups and its last part (a point, or a group whose instance it may name).
func splitPath(path string) ([]sunspecStep, sunspecStep) {
	var steps []sunspecStep
	for part := range strings.SplitSeq(path, ".") {
		name, rest, ok := strings.Cut(part, "[")
		n := 0
		if ok {
			n, _ = strconv.Atoi(strings.TrimSuffix(rest, "]"))
		}
		steps = append(steps, sunspecStep{group: name, index: n})
	}
	return steps[:len(steps)-1], steps[len(steps)-1]
}

// sunspecTarget is what a SunSpec address names in a model's schema: a point, a group (one instance, or every one),
// or the whole model.
type sunspecTarget struct {
	model *registry.ModelMeta
	// group: the group the point is in, or the group named; nil for the whole model.
	group *registry.GroupMeta
	point *registry.PointMeta
	// every: a repeating group named without its instance (every instance, as a list).
	every bool
}

// resolve finds what a address names in the registry's schema of its model. A model the gateway has no schema of (a
// vendor's own) is read whole, as its registers.
func resolve(a Address) (sunspecTarget, error) {
	meta := registry.ByID(uint16(a.Number))
	t := sunspecTarget{model: meta}
	if meta == nil || meta.Group == nil {
		if a.Name != "" {
			return t, fmt.Errorf("model %d is not one of the SunSpec models the gateway knows: read it whole (sunspec:%d), as its registers", a.Number, a.Number)
		}
		return t, nil
	}
	if a.Name == "" {
		return t, nil
	}
	steps, last := splitPath(a.Name)
	gm := meta.Group
	for _, s := range steps {
		child := gm.Group(s.group)
		if child == nil {
			return t, fmt.Errorf("model %d (%s) has no group %q in %s", a.Number, meta.Label, s.group, groupName(gm, meta))
		}
		if child.Repeating() && s.index == 0 {
			return t, fmt.Errorf("%s repeats: name its instance, %s[1]", s.group, s.group)
		}
		if !child.Repeating() && s.index > 1 {
			return t, fmt.Errorf("%s occurs once in model %d: %s or %s[1]", s.group, a.Number, s.group, s.group)
		}
		gm = child
	}
	if child := gm.Group(last.group); child != nil {
		if !child.Repeating() && last.index > 1 {
			return t, fmt.Errorf("%s occurs once in model %d: %s or %s[1]", last.group, a.Number, last.group, last.group)
		}
		t.group, t.every = child, child.Repeating() && last.index == 0
		return t, nil
	}
	if last.index > 0 {
		return t, fmt.Errorf("model %d (%s) has no group %q in %s", a.Number, meta.Label, last.group, groupName(gm, meta))
	}
	pm := gm.Point(last.group)
	if pm == nil {
		return t, fmt.Errorf("model %d (%s) has no point %q in %s", a.Number, meta.Label, last.group, groupName(gm, meta))
	}
	t.group, t.point = gm, pm
	return t, nil
}

func groupName(gm *registry.GroupMeta, meta *registry.ModelMeta) string {
	if gm == meta.Group {
		return "its top level"
	}
	return "group " + gm.Name
}

// scaled: a point whose value is its registers times a power of ten.
func scaled(pm *registry.PointMeta) bool { return pm.SF != "" }

// pointWire is what a SunSpec point is read as unless its tag says otherwise: a scaled point as a float64, an
// enumeration or bit field as its number (its words are value texts), text as a string.
func pointWire(pm *registry.PointMeta) pb.WireType {
	if scaled(pm) {
		return pb.WireType_FLOAT64
	}
	switch pm.Type {
	case "int16", "sunssf":
		return pb.WireType_INT16
	case "int32":
		return pb.WireType_INT32
	case "int64":
		return pb.WireType_INT64
	case "uint16", "enum16", "bitfield16", "count", "acc16", "pad":
		return pb.WireType_UINT16
	case "uint32", "enum32", "bitfield32", "acc32":
		return pb.WireType_UINT32
	case "uint64", "bitfield64", "acc64":
		return pb.WireType_UINT64
	case "float32":
		return pb.WireType_FLOAT32
	case "float64":
		return pb.WireType_FLOAT64
	case "string", "ipaddr", "ipv6addr", "eui48":
		return pb.WireType_STRING
	}
	return pb.WireType_JSON // a type the gateway has no number for: its registers
}

// checkSunSpec: the wire type a SunSpec address may be read as.
func checkSunSpec(a Address, it *pb.Item) error {
	t, err := resolve(a)
	if err != nil {
		return err
	}
	wt := it.GetWireType()
	if t.point == nil {
		if wt != pb.WireType_JSON {
			return fmt.Errorf("a whole model or group is a structure: read it as json")
		}
		return nil
	}
	want := pointWire(t.point)
	numeric := func(w pb.WireType) bool { return w >= pb.WireType_INT8 && w <= pb.WireType_FLOAT64 }
	switch {
	case want == pb.WireType_STRING || want == pb.WireType_JSON:
		if wt != want {
			return fmt.Errorf("%s is %s: read it as %s", t.point.Name, t.point.Type, strings.ToLower(want.String()))
		}
	case want == pb.WireType_FLOAT32 || want == pb.WireType_FLOAT64:
		if wt != pb.WireType_FLOAT32 && wt != pb.WireType_FLOAT64 {
			why := "a " + t.point.Type
			if scaled(t.point) {
				why = "scaled by " + t.point.SF
			}
			return fmt.Errorf("%s is %s, a number with a fraction: read it as float64 or float32", t.point.Name, why)
		}
	case !numeric(wt):
		return fmt.Errorf("%s is a %s: read it as a number (%s), or one of its bits", t.point.Name, t.point.Type, strings.ToLower(want.String()))
	}
	return nil
}

// sunspecValue is what a decoded model holds at a's point or group, as the gateway sends it; ok is false for a point
// the device does not implement (or whose scale factor it does not), or an instance it does not hold.
func sunspecValue(dm *sunspec.DecodedModel, a Address) (any, bool) {
	if dm.Group == nil || dm.Schema == nil {
		if a.Name != "" {
			return nil, false
		}
		regs := make([]any, len(dm.RawRegisters))
		for i, r := range dm.RawRegisters {
			regs[i] = uint64(r)
		}
		return regs, true
	}
	if a.Name == "" {
		return groupJSON(dm.Group, dm.Schema.Group), true
	}
	steps, last := splitPath(a.Name)
	g, gm := dm.Group, dm.Schema.Group
	for _, s := range steps {
		g, gm = instance(g, s), gm.Group(s.group)
		if g == nil || gm == nil {
			return nil, false
		}
	}
	if child := gm.Group(last.group); child != nil {
		if child.Repeating() && last.index == 0 {
			list := []any{}
			for _, inst := range g.GroupsNamed(last.group) {
				list = append(list, groupJSON(inst, child))
			}
			return list, true
		}
		inst := instance(g, last)
		if inst == nil {
			return nil, false
		}
		return groupJSON(inst, child), true
	}
	p := g.Point(last.group)
	if p == nil {
		return nil, false
	}
	return pointValue(p)
}

// instance: the instance of a group a step names (a group that occurs once, named without one, is its first).
func instance(g *sunspec.DecodedGroup, s sunspecStep) *sunspec.DecodedGroup {
	insts := g.GroupsNamed(s.group)
	i := max(s.index, 1)
	if i > len(insts) {
		return nil
	}
	return insts[i-1]
}

// groupJSON is a group instance as a structure: each point by name (null when not implemented), each nested group by
// name — a list of its instances when it repeats.
func groupJSON(g *sunspec.DecodedGroup, gm *registry.GroupMeta) map[string]any {
	out := map[string]any{}
	for i := range g.Points {
		p := &g.Points[i]
		if p.Type == "pad" {
			continue
		}
		if v, ok := pointValue(p); ok {
			out[p.Name] = v
		} else {
			out[p.Name] = nil
		}
	}
	for _, child := range gm.Groups {
		insts := g.GroupsNamed(child.Name)
		if !child.Repeating() {
			if len(insts) > 0 {
				out[child.Name] = groupJSON(insts[0], child)
			}
			continue
		}
		list := make([]any, len(insts))
		for i, inst := range insts {
			list[i] = groupJSON(inst, child)
		}
		out[child.Name] = list
	}
	return out
}

// pointValue is a decoded point as the gateway sends it: the engineering value of a scaled point (rounded to the
// decimals its scale factor gives), an integer as int64 or uint64, a float, text.
func pointValue(p *sunspec.DecodedPoint) (any, bool) {
	if !p.Implemented {
		return nil, false
	}
	if p.SFName != "" {
		if p.ScaledValue == nil || p.SFRawValue == nil {
			return nil, false
		}
		v := *p.ScaledValue
		if sf := int(*p.SFRawValue); sf < 0 {
			v, _ = strconv.ParseFloat(strconv.FormatFloat(v, 'f', -sf, 64), 64)
		}
		return v, true
	}
	switch v := p.RawValue.(type) {
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint16:
		return uint64(v), true
	case uint32:
		return uint64(v), true
	case uint64:
		return v, true
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, false
		}
		f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(v), 'g', -1, 32), 64)
		return f, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		return v, true
	case string:
		return v, true
	case []uint16:
		regs := make([]any, len(v))
		for i, r := range v {
			regs[i] = uint64(r)
		}
		return regs, true
	}
	return nil, false
}

// valueTexts: an enumeration's or bit field's words, from its schema (the symbol's label, or its name).
func valueTexts(pm *registry.PointMeta) *pb.ValueTexts {
	if len(pm.Symbols) == 0 {
		return nil
	}
	mode := ""
	switch {
	case strings.HasPrefix(pm.Type, "enum"):
		mode = "value"
	case strings.HasPrefix(pm.Type, "bitfield"):
		mode = "bits"
	default:
		return nil
	}
	out := &pb.ValueTexts{Mode: mode}
	for _, s := range pm.Symbols {
		text := s.Label
		if text == "" {
			text = s.Name
		}
		out.Entries = append(out.Entries, &pb.ValueText{Value: strconv.Itoa(s.Value), Text: text})
	}
	return out
}

// sunspecDevices: the SunSpec model chain of each unit the connection reads, found once and found again when a
// device's chain changes. A unit that has none is asked again after sunspecRetry.
type sunspecDevices struct {
	mu    sync.Mutex
	devs  map[uint8]*sunspec.Device
	not   map[uint8]time.Time
	notOf map[uint8]error
}

const sunspecRetry = 30 * time.Second

// errNotSunSpec: the unit has no SunSpec map where the connection looks.
var errNotSunSpec = errors.New("not a SunSpec device")

// sunspecOptions: where the connection looks for the "SunS" marker, in which registers, and how many models it reads.
func sunspecOptions(c Config, u uint8) (*sunspec.DiscoverOptions, error) {
	o := &sunspec.DiscoverOptions{UnitID: u, RegType: gomodbus.HoldingRegister, MaxModels: c.SunspecMaxModels}
	switch c.SunspecRegisters {
	case "", "holding":
	case "input":
		o.RegType = gomodbus.InputRegister
	default:
		return nil, fmt.Errorf("%q is not where SunSpec models are (holding or input)", c.SunspecRegisters)
	}
	switch c.SunspecBase {
	case "", "search":
	case "0", "40000", "50000":
		n, _ := strconv.Atoi(c.SunspecBase)
		o.BaseAddresses = []uint16{uint16(n)}
	default:
		return nil, fmt.Errorf("%q is not a SunSpec base address (search, 0, 40000 or 50000)", c.SunspecBase)
	}
	if c.SunspecMaxModels < 0 || c.SunspecMaxModels > 1000 {
		return nil, fmt.Errorf("models read: 1 to 1000")
	}
	return o, nil
}

// sunspecDevice is unit u's SunSpec device, its model chain found on first use. An error that is not the device's
// answer is the connection's.
func (c *conn) sunspecDevice(ctx context.Context, u uint8) (*sunspec.Device, error) {
	if !c.cfg.Sunspec {
		return nil, fmt.Errorf("%w: SunSpec is off on this connection (its SunSpec device setting)", errNotSunSpec)
	}
	s := &c.sunspec
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.devs[u]; d != nil {
		return d, nil
	}
	if at, ok := s.not[u]; ok && time.Since(at) < sunspecRetry {
		return nil, s.notOf[u]
	}
	opts, err := sunspecOptions(c.cfg, u)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errNotSunSpec, err)
	}
	d, err := sunspec.Discover(ctx, c.line.cl, opts)
	if err != nil {
		if errors.Is(err, sunspec.ErrNotSunSpec) || refused(c.failed(err)) || errors.Is(err, sunspec.ErrModelChainInvalid) ||
			errors.Is(err, sunspec.ErrModelChainLimitExceeded) || errors.Is(err, sunspec.ErrModelChanged) {
			if s.not == nil {
				s.not, s.notOf = map[uint8]time.Time{}, map[uint8]error{}
			}
			why := fmt.Errorf("%w: unit %d: %v", errNotSunSpec, u, err)
			s.not[u], s.notOf[u] = time.Now(), why
			return nil, why
		}
		return nil, err
	}
	if s.devs == nil {
		s.devs = map[uint8]*sunspec.Device{}
	}
	delete(s.not, u)
	s.devs[u] = d
	return d, nil
}

// forget: unit u's model chain is not what was found (a model changed): it is found again on the next read.
func (c *conn) forget(u uint8) {
	c.sunspec.mu.Lock()
	delete(c.sunspec.devs, u)
	c.sunspec.mu.Unlock()
}

// modelInstance is the instance of a's model the device holds, or nil.
func modelInstance(d *sunspec.Device, a Address) *sunspec.ModelInstance {
	insts := d.ModelsByID(uint16(a.Number))
	if a.Instance > len(insts) {
		return nil
	}
	return &insts[a.Instance-1]
}

// readSunSpec reads SunSpec points: per unit, each model they name once, neighbouring models in one request (up to
// 125 registers), and each point from its decoded model. A point the device does not hold or implement is bad; a
// changed model chain is found again on the next read.
func (c *conn) readSunSpec(ctx context.Context, pts []point, out []*pb.Value) error {
	byUnit := map[uint8][]point{}
	var units []uint8
	for _, p := range pts {
		if _, ok := byUnit[p.u]; !ok {
			units = append(units, p.u)
		}
		byUnit[p.u] = append(byUnit[p.u], p)
	}
	for _, u := range units {
		d, err := c.sunspecDevice(ctx, u)
		if err != nil {
			if errors.Is(err, errNotSunSpec) {
				continue
			}
			return err
		}
		var insts []sunspec.ModelInstance
		var at []int
		for _, p := range byUnit[u] {
			mi := modelInstance(d, p.a)
			if mi == nil {
				at = append(at, -1)
				continue
			}
			k := slices.IndexFunc(insts, func(x sunspec.ModelInstance) bool { return x.Header.StartAddress == mi.Header.StartAddress })
			if k < 0 {
				k = len(insts)
				insts = append(insts, *mi)
			}
			at = append(at, k)
		}
		if len(insts) == 0 {
			continue
		}
		// In chain order, so that neighbouring models share a request.
		order := make([]int, len(insts))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(x, y int) int { return int(insts[x].Header.StartAddress) - int(insts[y].Header.StartAddress) })
		sorted := make([]sunspec.ModelInstance, len(insts))
		for i, k := range order {
			sorted[i] = insts[k]
		}
		res, _ := d.ReadModels(ctx, sorted)
		models := make([]*sunspec.DecodedModel, len(insts))
		for i, r := range res {
			switch {
			case r.Err == nil:
				models[order[i]] = r.Model
			case errors.Is(r.Err, sunspec.ErrModelChanged):
				c.forget(u)
			case refused(c.failed(r.Err)) || errors.Is(r.Err, sunspec.ErrDecode):
			default:
				return r.Err // the connection failed
			}
		}
		ts := time.Now().UnixMilli()
		for j, p := range byUnit[u] {
			if at[j] < 0 || models[at[j]] == nil {
				continue
			}
			if v, ok := sunspecValue(models[at[j]], p.a); ok {
				out[p.i] = drv.ToValue(p.it.GetItemId(), v, ts)
			}
		}
	}
	return nil
}

// writeSunSpec writes a SunSpec point, or the points of a model or group given as a structure.
func (c *conn) writeSunSpec(ctx context.Context, u uint8, a Address, v any) error {
	t, err := resolve(a)
	if err != nil {
		return refuse("%v", err)
	}
	if t.point != nil && t.point.Access != "RW" {
		return refuse("%s of model %d is read-only", t.point.Name, a.Number)
	}
	d, err := c.sunspecDevice(ctx, u)
	if err != nil {
		if errors.Is(err, errNotSunSpec) {
			return refuse("%v", err)
		}
		return err
	}
	mi := modelInstance(d, a)
	if mi == nil {
		return refuse("the device has no model %d (instance %d)", a.Number, a.Instance)
	}
	if t.point == nil {
		return c.writeSunSpecGroup(ctx, d, *mi, a, t, v)
	}
	val, err := sunspecWriteValue(t.point, v)
	if err != nil {
		return refuse("%v", err)
	}
	return c.writeSunSpecPoint(ctx, d, *mi, sunspecWrite{path: a.Name, meta: t.point, val: val})
}

// writeSunSpecPoint writes one point with go-sunspec's WritePoint: the model read first (its scale factor is the
// device's current one), the point's registers written with function 16, the model read back.
func (c *conn) writeSunSpecPoint(ctx context.Context, d *sunspec.Device, mi sunspec.ModelInstance, w sunspecWrite) error {
	_, err := d.WritePoint(ctx, mi, w.path, w.val)
	return c.sunspecError(d.UnitID, err)
}

// sunspecError is what a request about a model failed with: a refusal of the write, or the line's failure.
func (c *conn) sunspecError(u uint8, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sunspec.ErrModelChanged):
		c.forget(u)
		return refuse("the device's models changed: written again after the next read finds them")
	case errors.Is(err, sunspec.ErrPointNotWritable), errors.Is(err, sunspec.ErrPointNotFound), errors.Is(err, sunspec.ErrEncode),
		errors.Is(err, sunspec.ErrWriteRefused):
		return refuse("%v", err)
	}
	return c.failed(err)
}

// sunspecWriteValue: the value the core sent, as go-sunspec encodes it — a number for a number, an enumeration or bit
// field by its number, text for text.
func sunspecWriteValue(pm *registry.PointMeta, v any) (any, error) {
	if pointWire(pm) == pb.WireType_STRING {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s is text", pm.Name)
		}
		return s, nil
	}
	switch x := v.(type) {
	case bool:
		if x {
			return int64(1), nil
		}
		return int64(0), nil
	case int64, uint64, float64:
		return x, nil
	case string:
		// An enumeration's symbol by its name, as its value texts show it.
		for _, s := range pm.Symbols {
			if strings.EqualFold(s.Name, x) || (s.Label != "" && strings.EqualFold(s.Label, x)) {
				return int64(s.Value), nil
			}
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil, fmt.Errorf("%s takes a number", pm.Name)
		}
		return f, nil
	}
	return nil, fmt.Errorf("%s takes a number", pm.Name)
}

// sunspecIdentity names the device by its common model: manufacturer, model, version and serial number.
func (c *conn) sunspecIdentity(ctx context.Context, u uint8) (drv.Words, bool) {
	d, err := c.sunspecDevice(ctx, u)
	if err != nil {
		return drv.Words{}, false
	}
	n := len(d.Discovery.Models)
	plain := drv.Say("SunSpec at {base}, {models} models", "base", d.Discovery.BaseAddress, "models", n)
	if n == 1 {
		plain = drv.Say("SunSpec at {base}, 1 model", "base", d.Discovery.BaseAddress)
	}
	mi := d.ModelByID(1)
	if mi == nil {
		return plain, true
	}
	dm, err := d.ReadModel(ctx, *mi)
	if err != nil {
		_ = c.failed(err)
		return plain, true
	}
	if n == 1 {
		return drv.Say("SunSpec at {base}, 1 model: {device}", "base", d.Discovery.BaseAddress, "device", commonName(dm)), true
	}
	return drv.Say("SunSpec at {base}, {models} models: {device}", "base", d.Discovery.BaseAddress, "models", n, "device", commonName(dm)), true
}

// commonName: the common model's manufacturer, model, version and serial number, as far as the device gives them.
func commonName(dm *sunspec.DecodedModel) string {
	var parts []string
	for _, n := range []string{"Mn", "Md", "Vr"} {
		if p := dm.Point(n); p != nil && p.Implemented {
			if s, ok := p.RawValue.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
	}
	if p := dm.Point("SN"); p != nil && p.Implemented {
		if s, ok := p.RawValue.(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, "serial "+strings.TrimSpace(s))
		}
	}
	return strings.Join(parts, " ")
}
