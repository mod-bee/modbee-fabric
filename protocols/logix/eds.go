// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/eds"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A device's EDS (its Electronic Data Sheet, pasted as text) describes its parameters, assemblies and I/O
// connections. With one, the I/O connection's settings are checked against it and what the person did not type is
// taken from it; its parameters are points (@Param<n>) of the attribute each names, typed, ranged and named as it
// says; browse lists its parameters, assemblies and connections.

// edsInfo is a parsed EDS.
type edsInfo struct {
	device     eds.Device
	params     map[int]eds.Param
	order      []int
	assemblies map[uint32]eds.Assembly // by instance
	byNumber   map[int]eds.Assembly    // by AssemN
	conns      []eds.Connection
}

func loadEDS(text string) (*edsInfo, error) {
	f, err := eds.ParseString(text)
	if err != nil {
		return nil, fmt.Errorf("the EDS: %w", err)
	}
	for _, is := range eds.Validate(f) {
		if is.Severity == eds.Error {
			return nil, fmt.Errorf("the EDS: %s", is)
		}
	}
	info := &edsInfo{params: map[int]eds.Param{}, assemblies: map[uint32]eds.Assembly{}, byNumber: map[int]eds.Assembly{}}
	if info.device, err = f.Device(); err != nil {
		return nil, err
	}
	ps, err := f.Params()
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		info.params[p.Number] = p
		info.order = append(info.order, p.Number)
	}
	as, err := f.Assemblies()
	if err != nil {
		return nil, err
	}
	for _, a := range as {
		info.byNumber[a.Number] = a
		if inst, ok := a.Instance(); ok {
			info.assemblies[inst] = a
		}
	}
	if info.conns, err = f.Connections(); err != nil {
		return nil, err
	}
	return info, nil
}

// ref is a ParamN or AssemN reference's number, 0 when s is not one.
func ref(s, prefix string) int {
	if !strings.HasPrefix(s, prefix) {
		return 0
	}
	n, _ := strconv.Atoi(s[len(prefix):])
	return n
}

// number is an EDS number (decimal or 0x hex), and whether s is one.
func edsNumber(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 0, 64)
	return n, err == nil
}

// value is a size or RPI field: a number, a parameter's default, or an assembly's size.
func (e *edsInfo) value(field string) (int64, bool) {
	if n, ok := edsNumber(field); ok {
		return n, true
	}
	if p, ok := e.params[ref(field, "Param")]; ok {
		return edsNumber(p.Default)
	}
	if a, ok := e.byNumber[ref(field, "Assem")]; ok && a.Size > 0 {
		return int64(a.Size), true
	}
	return 0, false
}

// points are a connection's configuration assembly and its O->T and T->O connection points, from its path.
func points(c eds.Connection) (cfg, ot, to uint32, ok bool) {
	var cps []uint32
	for _, seg := range c.Path {
		l, isLogical := seg.(cip.LogicalSegment)
		switch {
		case !isLogical:
		case l.Type == cip.LogicalInstance:
			cfg = l.Value
		case l.Type == cip.LogicalConnectionPoint:
			cps = append(cps, l.Value)
		}
	}
	if len(cps) < 2 {
		return 0, 0, 0, false
	}
	return cfg, cps[0], cps[1], true
}

// connection is the EDS connection the I/O settings use: the one they name, else the first of their kind.
func (e *edsInfo) connection(io IOConfig) (eds.Connection, bool) {
	words := map[string]string{"exclusive-owner": "exclusive owner", "input-only": "input only", "listen-only": "listen only"}[io.IO]
	for _, c := range e.conns {
		if io.EDSConnection > 0 && c.Number == io.EDSConnection {
			return c, true
		}
	}
	if io.EDSConnection > 0 {
		return eds.Connection{}, false
	}
	for _, c := range e.conns {
		if _, _, _, ok := points(c); ok && strings.Contains(strings.ToLower(c.Name), words) {
			return c, true
		}
	}
	for _, c := range e.conns {
		size, _ := e.value(c.OTSize)
		if _, _, _, ok := points(c); ok && io.IO == "exclusive-owner" && size > 0 {
			return c, true
		}
	}
	return eds.Connection{}, false
}

// fill checks the I/O settings against the EDS and takes from it what given (the settings as typed) leaves out.
func (e *edsInfo) fill(io *IOConfig, given map[string]json.RawMessage) error {
	if io.IO == "" || io.IO == "none" {
		return nil
	}
	typed := func(k string) bool {
		v, ok := given[k]
		return ok && string(v) != "null" && string(v) != `""`
	}
	c, ok := e.connection(*io)
	if !ok {
		if io.EDSConnection > 0 {
			return fmt.Errorf("the EDS has no Connection%d", io.EDSConnection)
		}
		if !typed("inputInstance") || !typed("outputInstance") {
			return fmt.Errorf("the EDS describes no %s connection: name one (EDS connection) or type the assemblies", strings.ReplaceAll(io.IO, "-", " "))
		}
	}
	cfg, ot, to, _ := points(c)
	for _, a := range []struct {
		key  string
		inst *int
		eds  uint32
	}{{"configInstance", &io.ConfigInstance, cfg}, {"outputInstance", &io.OutputInstance, ot}, {"inputInstance", &io.InputInstance, to}} {
		if !typed(a.key) {
			*a.inst = int(a.eds)
		} else if _, known := e.assemblies[uint32(*a.inst)]; !known && *a.inst != 0 {
			return fmt.Errorf("%s %d: the EDS has no assembly %d", a.key, *a.inst, *a.inst)
		}
	}
	for _, s := range []struct {
		key  string
		size *int
		inst int
	}{{"inputSize", &io.InputSize, io.InputInstance}, {"outputSize", &io.OutputSize, io.OutputInstance}} {
		a, ok := e.assemblies[uint32(s.inst)]
		switch {
		case !ok:
		case !typed(s.key):
			*s.size = a.Size
		case *s.size != a.Size:
			return fmt.Errorf("%s %d: the EDS gives assembly %d %d octets", s.key, *s.size, s.inst, a.Size)
		}
	}
	if err := e.rpi(io, c, typed("rpiMs")); err != nil {
		return err
	}
	// The configuration is the owner's to send; other connections name the assembly without data.
	if a, ok := e.assemblies[uint32(io.ConfigInstance)]; ok && io.ConfigInstance != 0 && io.IO == "exclusive-owner" {
		if !typed("configData") {
			data, err := e.defaults(a)
			if err != nil {
				return err
			}
			io.ConfigData = hex.EncodeToString(data)
		} else if b, err := hex.DecodeString(strings.ReplaceAll(io.ConfigData, " ", "")); err == nil && a.Size > 0 && len(b) != a.Size {
			return fmt.Errorf("configData: %d octets; the EDS gives configuration assembly %d %d", len(b), io.ConfigInstance, a.Size)
		}
	}
	d := e.device
	key := fmt.Sprintf("%d/%d/%d/%d.%d", d.VendorID, uint16(d.DeviceType), d.ProductCode, d.Revision.Major, d.Revision.Minor)
	if !typed("electronicKey") {
		io.ElectronicKey = key
		if !typed("keying") {
			io.Keying = "compatible"
		}
	} else if want := strings.Join(strings.Split(key, "/")[:3], "/") + "/"; !strings.HasPrefix(strings.TrimSpace(io.ElectronicKey), want) {
		return fmt.Errorf("electronic key %s: the EDS is of %s (vendor/device type/product code %s)", io.ElectronicKey, d.ProductName, strings.TrimSuffix(want, "/"))
	}
	return nil
}

// rpi fills the packet interval from the EDS connection, or checks a typed one against the RPI parameter's range.
func (e *edsInfo) rpi(io *IOConfig, c eds.Connection, typed bool) error {
	us, known := e.value(c.TORPI)
	if !typed {
		if known && us > 0 {
			io.RpiMs = float64(us) / 1000
		}
		return nil
	}
	p, ok := e.params[ref(c.TORPI, "Param")]
	if !ok {
		return nil
	}
	got := int64(time.Duration(io.RpiMs*float64(time.Millisecond)) / time.Microsecond)
	if lo, ok := edsNumber(p.Min); ok && got < lo {
		return fmt.Errorf("rpiMs %v: the EDS's least is %v ms", io.RpiMs, float64(lo)/1000)
	}
	if hi, ok := edsNumber(p.Max); ok && hi > 0 && got > hi {
		return fmt.Errorf("rpiMs %v: the EDS's most is %v ms", io.RpiMs, float64(hi)/1000)
	}
	return nil
}

// defaults is an assembly's data as its members' parameters' defaults give it (padding zero).
func (e *edsInfo) defaults(a eds.Assembly) ([]byte, error) {
	var out []byte
	for _, m := range a.Members {
		if m.Bits%8 != 0 {
			return nil, fmt.Errorf("the EDS's assembly %s has members that are not whole octets: type the configuration data", a.Name)
		}
		b := make([]byte, m.Bits/8)
		if p, ok := e.params[ref(m.Ref, "Param")]; ok {
			if v, ok := edsNumber(p.Default); ok {
				for i := range b {
					b[i] = byte(v >> (8 * i))
				}
			}
		}
		out = append(out, b...)
	}
	if a.Size > len(out) {
		out = append(out, make([]byte, a.Size-len(out))...)
	}
	return out, nil
}

// paramWire is the wire type and count a parameter reads as.
func paramWire(p eds.Param) (pb.WireType, int) {
	switch p.Type {
	case cip.TypeBOOL:
		return pb.WireType_BOOL, 1
	case cip.TypeShortString, cip.TypeSTRING:
		return pb.WireType_STRING, 1
	}
	w, ok := wireOf[p.Type]
	if !ok || p.Type.Size() == 0 {
		return pb.WireType_BYTES, max(p.Size, 1)
	}
	return w, max(p.Size/p.Type.Size(), 1)
}

// readOnly: the parameter's descriptor says it is not written (bit 4).
func readOnly(p eds.Param) bool { return p.Descriptor&0x0010 != 0 }

// paramPoint is the attribute a parameter point reads: the one its link path names, else its Parameter object
// instance's value (class 0x0F, attribute 1).
func (e *edsInfo) paramPoint(p point) (point, eds.Param, error) {
	if e == nil {
		return point{}, eds.Param{}, refuse("@Param%d: the connection has no EDS", p.param)
	}
	ep, ok := e.params[p.param]
	if !ok {
		return point{}, eds.Param{}, refuse("the EDS has no Param%d", p.param)
	}
	q := p
	q.kind, q.class, q.instance, q.attribute = kindAttr, 0x0F, uint32(p.param), 1
	if len(ep.Path) > 0 {
		cl, ok1 := ep.Path.Class()
		in, ok2 := ep.Path.Instance()
		at, ok3 := ep.Path.Attribute()
		if !ok1 || !ok2 || !ok3 {
			return point{}, ep, refuse("Param%d's path %s is not an attribute", p.param, ep.Path)
		}
		q.class, q.instance, q.attribute = cl, in, int(at)
	}
	return q, ep, nil
}

// describe is a parameter as browse shows it: its units, range, choices and help.
func describeParam(p eds.Param) string {
	parts := []string{p.Type.String()}
	if p.Units != "" {
		parts = append(parts, p.Units)
	}
	if p.Min != "" || p.Max != "" {
		parts = append(parts, fmt.Sprintf("%s to %s", p.Min, p.Max))
	}
	if p.Default != "" {
		parts = append(parts, "default "+p.Default)
	}
	if len(p.Enum) > 0 {
		var names []string
		for _, v := range p.Enum {
			names = append(names, fmt.Sprintf("%d %s", v.Value, v.Name))
		}
		parts = append(parts, strings.Join(names, ", "))
	}
	if readOnly(p) {
		parts = append(parts, "read only")
	}
	if p.Help != "" {
		parts = append(parts, p.Help)
	}
	return strings.Join(parts, "; ")
}
