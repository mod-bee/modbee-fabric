// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/server/object"
)

// BACnetReliability values the server sets.
const (
	reliable             uint32 = 0  // no-fault-detected
	overRange            uint32 = 2  // over-range
	underRange           uint32 = 3  // under-range
	unreliableOther      uint32 = 7  // unreliable-other
	communicationFailure uint32 = 12 // communication-failure
)

// reliabilityOf is the Reliability of a gateway quality (OPC codes, as core keeps them): Good is no fault; not
// connected and stale are a communication failure (the gateway never passes off an old value as live); anything else
// is unreliable.
func reliabilityOf(q int) uint32 {
	switch q {
	case 192, 2:
		return reliable
	case 522, 516:
		return communicationFailure
	}
	return unreliableOther
}

// valued is what every served point is: a Point or a Value object of go-bacnet.
type valued interface {
	object.Object
	PresentValue() bacnet.ApplicationValue
	SetPresentValue(bacnet.ApplicationValue) error
	SetReliability(uint32)
}

// newObject is the object a row becomes.
func newObject(p Point) (valued, error) {
	ot := objectTypes[p.ObjectType]
	desc := p.Description
	switch ot.family {
	case analog, binary, multiState:
		cfg := object.PointConfig{
			Instance: p.Instance, Name: p.Path, Description: desc, Commandable: p.Commandable, Units: p.Units,
			COVIncrement: float32(p.COVIncrement), ActiveText: p.ActiveText, InactiveText: p.InactiveText,
			NumberOfStates: p.States, State: 1, StateText: textsOrNil(p.StateText), Events: eventsOf(p),
		}
		switch ot.t {
		case bacnet.ObjectTypeAnalogInput:
			return object.NewAnalogInput(cfg)
		case bacnet.ObjectTypeAnalogOutput:
			return object.NewAnalogOutput(cfg)
		case bacnet.ObjectTypeAnalogValue:
			return object.NewAnalogValue(cfg)
		case bacnet.ObjectTypeBinaryInput:
			return object.NewBinaryInput(cfg)
		case bacnet.ObjectTypeBinaryOutput:
			return object.NewBinaryOutput(cfg)
		case bacnet.ObjectTypeBinaryValue:
			return object.NewBinaryValue(cfg)
		case bacnet.ObjectTypeMultiStateInput:
			return object.NewMultiStateInput(cfg)
		case bacnet.ObjectTypeMultiStateOutput:
			return object.NewMultiStateOutput(cfg)
		default:
			return object.NewMultiStateValue(cfg)
		}
	case characterString:
		return object.NewCharacterStringValue(object.ValueConfig{Instance: p.Instance, Name: p.Path, Description: desc, Commandable: p.Commandable})
	case integer:
		return object.NewIntegerValue(object.ValueConfig{Instance: p.Instance, Name: p.Path, Description: desc, Commandable: p.Commandable, Units: p.Units})
	default:
		return object.NewPositiveIntegerValue(object.ValueConfig{Instance: p.Instance, Name: p.Path, Description: desc, Commandable: p.Commandable, Units: p.Units})
	}
}

func textsOrNil(t []string) []string {
	if len(t) == 0 {
		return nil
	}
	return t
}

// eventsOf is a row's intrinsic reporting, through the device's Notification Class, for every transition.
func eventsOf(p Point) *object.EventConfig {
	e := p.Events
	if e == nil {
		return nil
	}
	cfg := &object.EventConfig{
		NotificationClass: notificationClass, NotifyType: object.NotifyAlarm, TimeDelay: e.TimeDelay,
		EventEnable: object.EnableToOffNormal | object.EnableToFault | object.EnableToNormal,
		Deadband:    float32(e.Deadband), AlarmValues: e.AlarmValues, FaultValues: e.FaultValues,
	}
	if e.NotifyType == "event" {
		cfg.NotifyType = object.NotifyEvent
	}
	if e.HighLimit != nil {
		cfg.HighLimit, cfg.LimitEnable = float32(*e.HighLimit), cfg.LimitEnable|object.LimitEnableHigh
	}
	if e.LowLimit != nil {
		cfg.LowLimit, cfg.LimitEnable = float32(*e.LowLimit), cfg.LimitEnable|object.LimitEnableLow
	}
	if len(e.AlarmValues) > 0 && objectTypes[p.ObjectType].family == binary {
		cfg.AlarmValue, cfg.AlarmValues = e.AlarmValues[0], nil
	}
	return cfg
}

// presentOf is a tag's live value as the object's present value, and the Reliability it has: a value the object cannot
// hold (a multi-state value beyond its states, an integer beyond 32 bits) keeps the present value and is over- or
// under-range.
func presentOf(p Point, v any) (bacnet.ApplicationValue, uint32) {
	ot := objectTypes[p.ObjectType]
	if ot.family == characterString {
		if s, ok := v.(string); ok {
			return object.CharString(s), reliable
		}
		b, err := json.Marshal(v)
		if err != nil {
			return bacnet.ApplicationValue{}, unreliableOther
		}
		return object.CharString(string(b)), reliable
	}
	n, ok := number(v)
	if !ok || math.IsNaN(n) {
		return bacnet.ApplicationValue{}, unreliableOther
	}
	ranged := func(lo, hi float64) uint32 {
		switch {
		case n > hi:
			return overRange
		case n < lo:
			return underRange
		}
		return reliable
	}
	switch ot.family {
	case analog:
		if r := ranged(-math.MaxFloat32, math.MaxFloat32); r != reliable {
			return bacnet.ApplicationValue{}, r
		}
		return bacnet.RealValue(float32(n)), reliable
	case binary:
		if n != 0 {
			return bacnet.EnumValue(1), reliable
		}
		return bacnet.EnumValue(0), reliable
	case multiState:
		if r := ranged(1, float64(p.States)); r != reliable {
			return bacnet.ApplicationValue{}, r
		}
		return bacnet.UnsignedValue(uint64(n)), reliable
	case integer:
		if r := ranged(math.MinInt32, math.MaxInt32); r != reliable {
			return bacnet.ApplicationValue{}, r
		}
		return bacnet.SignedValue(int64(n)), reliable
	default:
		if r := ranged(0, math.MaxUint32); r != reliable {
			return bacnet.ApplicationValue{}, r
		}
		return bacnet.UnsignedValue(uint64(n)), reliable
	}
}

// number is a JSON value as a number (true 1, false 0).
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case uint64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint32:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// kindOf is the datatype of an object's present value.
func kindOf(f family) bacnet.ValueKind {
	switch f {
	case analog:
		return bacnet.ValueReal
	case binary:
		return bacnet.ValueEnumerated
	case multiState, positiveInteger:
		return bacnet.ValueUnsigned
	case integer:
		return bacnet.ValueSigned
	}
	return bacnet.ValueCharacterString
}

// tagValueOf is a written present value as the tag's value: a bool tag true or false, an int tag a whole number (a REAL
// with a fraction is out of range), a float a number, a string its text. The error is the BACnet error to answer.
func tagValueOf(p Point, v bacnet.ApplicationValue) (any, error) {
	ot := objectTypes[p.ObjectType]
	if v.Kind != kindOf(ot.family) {
		return nil, object.ErrInvalidDataType
	}
	var n float64
	switch v.Kind {
	case bacnet.ValueCharacterString:
		s, err := v.Character.Text()
		if err != nil {
			return nil, object.ErrValueOutOfRange
		}
		return s, nil
	case bacnet.ValueReal:
		if math.IsNaN(float64(v.Real)) || math.IsInf(float64(v.Real), 0) {
			return nil, object.ErrValueOutOfRange
		}
		n = float64(v.Real)
	case bacnet.ValueEnumerated:
		if v.Enumerated > 1 {
			return nil, object.ErrValueOutOfRange
		}
		n = float64(v.Enumerated)
	case bacnet.ValueUnsigned:
		if ot.family == multiState && (v.Unsigned < 1 || v.Unsigned > uint64(p.States)) {
			return nil, object.ErrValueOutOfRange
		}
		if v.Unsigned > math.MaxUint32 {
			return nil, object.ErrValueOutOfRange
		}
		n = float64(v.Unsigned)
	case bacnet.ValueSigned:
		if v.Signed < math.MinInt32 || v.Signed > math.MaxInt32 {
			return nil, object.ErrValueOutOfRange
		}
		n = float64(v.Signed)
	}
	switch p.DataType {
	case "bool":
		return n != 0, nil
	case "int":
		if n != math.Trunc(n) {
			return nil, object.ErrValueOutOfRange
		}
		return int64(n), nil
	}
	return n, nil
}

// effective is a commandable object's present value once w is applied to its priority array (or false when the
// object has none).
func effective(ctx context.Context, o object.Object, w object.Write) (bacnet.ApplicationValue, bool, error) {
	pa, err := o.ReadProperty(ctx, bacnet.PropertyReference{Identifier: bacnet.PropertyPriorityArray})
	if err != nil {
		return bacnet.ApplicationValue{}, false, nil
	}
	rd, err := o.ReadProperty(ctx, bacnet.PropertyReference{Identifier: bacnet.PropertyRelinquishDefault})
	if err != nil || len(pa.Elements) != 16 {
		return bacnet.ApplicationValue{}, false, nil
	}
	prio := w.Priority
	if prio == 0 {
		prio = 16
	}
	if prio > 16 {
		return bacnet.ApplicationValue{}, true, object.ErrValueOutOfRange
	}
	slots := make([]bacnet.ApplicationValue, 16)
	for i, el := range pa.Elements {
		slots[i] = el.Value
	}
	slots[prio-1] = w.Value
	for _, s := range slots {
		if s.Kind != bacnet.ValueNull {
			return s, true, nil
		}
	}
	return rd, true, nil
}

// same reports whether two present values are equal.
func same(a, b bacnet.ApplicationValue) bool {
	ea, err1 := bacnet.AppendApplicationValue(nil, a)
	eb, err2 := bacnet.AppendApplicationValue(nil, b)
	return err1 == nil && err2 == nil && string(ea) == string(eb)
}

// ── the Notification Class's recipients ──────────────────────────────────────────────────────────────────────────

var transitionBits = map[string]uint8{"offnormal": 1 << object.TransitionToOffNormal, "fault": 1 << object.TransitionToFault, "normal": 1 << object.TransitionToNormal}

func transitionsOf(names []string) uint8 {
	var b uint8
	for _, n := range names {
		b |= transitionBits[n]
	}
	return b
}

func namesOf(bits uint8) []string {
	out := []string{}
	for _, n := range []string{"offnormal", "fault", "normal"} {
		if bits&transitionBits[n] != 0 {
			out = append(out, n)
		}
	}
	return out
}

// parseTime is "HH:MM:SS" or "HH:MM:SS.hh".
func parseTime(s string) (bacnet.Time, error) {
	whole, frac, _ := strings.Cut(s, ".")
	t, err := time.Parse("15:04:05", whole)
	if err != nil {
		return bacnet.Time{}, fmt.Errorf("%q is not a time of day (HH:MM:SS)", s)
	}
	h := 0
	if frac != "" {
		if h, err = strconv.Atoi((frac + "0")[:2]); err != nil {
			return bacnet.Time{}, fmt.Errorf("%q is not a time of day (HH:MM:SS)", s)
		}
	}
	return bacnet.Time{Hour: uint8(t.Hour()), Minute: uint8(t.Minute()), Second: uint8(t.Second()), Hundredths: uint8(h)}, nil
}

func timeText(t bacnet.Time) string {
	s := fmt.Sprintf("%02d:%02d:%02d", t.Hour, t.Minute, t.Second)
	if t.Hundredths != 0 {
		s += fmt.Sprintf(".%02d", t.Hundredths)
	}
	return s
}

// destinationOf is a recipient as the Notification Class holds it: a device, or an address (ip:port is a B/IP MAC, 0x…
// any MAC, on its network).
func destinationOf(r Recipient) (object.Destination, error) {
	d := object.Destination{ValidDays: r.ValidDays, Network: r.Network, ProcessID: r.ProcessID, Confirmed: r.Confirmed, Transitions: transitionsOf(r.Transitions)}
	var err error
	if d.From, err = parseTime(r.From); err != nil {
		return d, err
	}
	if d.To, err = parseTime(r.To); err != nil {
		return d, err
	}
	switch {
	case r.Device != nil && r.Address == nil:
		d.Device = &bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeDevice, Instance: *r.Device}
	case r.Address != nil && r.Device == nil:
		if d.MAC, err = macOf(*r.Address); err != nil {
			return d, err
		}
	default:
		return d, fmt.Errorf("a recipient is a device or an address")
	}
	return d, nil
}

func macOf(a string) ([]byte, error) {
	if h, ok := strings.CutPrefix(strings.ToLower(a), "0x"); ok {
		b, err := hex.DecodeString(h)
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("%q is not a MAC", a)
		}
		return b, nil
	}
	ap, err := netip.ParseAddrPort(a)
	if err != nil || !ap.Addr().Is4() {
		return nil, fmt.Errorf("%q is not a recipient address (ip:port, or a MAC such as 0x0c)", a)
	}
	ip := ap.Addr().As4()
	return append(ip[:], byte(ap.Port()>>8), byte(ap.Port())), nil
}

// recipientOf is a destination as core keeps it.
func recipientOf(d object.Destination) Recipient {
	r := Recipient{Network: d.Network, ProcessID: d.ProcessID, Confirmed: d.Confirmed, Transitions: namesOf(d.Transitions), ValidDays: d.ValidDays, From: timeText(d.From), To: timeText(d.To)}
	if d.Device != nil {
		n := d.Device.Instance
		r.Device = &n
		return r
	}
	var a string
	if len(d.MAC) == 6 {
		a = netip.AddrPortFrom(netip.AddrFrom4([4]byte(d.MAC[:4])), uint16(d.MAC[4])<<8|uint16(d.MAC[5])).String()
	} else {
		a = "0x" + hex.EncodeToString(d.MAC)
	}
	r.Address = &a
	return r
}

// ── Structured Views of the tag folders ──────────────────────────────────────────────────────────────────────────

// BACnetNodeType of the views: the root an organizational node, each folder a collection.
const (
	nodeOrganizational uint32 = 4
	nodeCollection     uint32 = 8
)

type view struct {
	instance    uint32
	name        string
	nodeType    uint32
	subs        []object.DeviceObjectReference
	annotations []string
}

// viewsOf are the Structured Views of the served objects' folders: the root (instance 1, "/") holds the top folders and
// the objects at the root, each folder (instances from 2, by path) its subfolders and objects. Each is named by its
// folder path with a closing "/", so no view takes a tag's name.
func viewsOf(points []Point) []view {
	folders := map[string]bool{"": true}
	for _, p := range points {
		for f := folderOf(p.Path); f != ""; f = folderOf(f) {
			folders[f] = true
		}
	}
	paths := make([]string, 0, len(folders))
	for f := range folders {
		paths = append(paths, f)
	}
	sort.Strings(paths) // "" first
	ids := map[string]uint32{}
	out := make([]view, len(paths))
	for i, f := range paths {
		ids[f] = uint32(i + 1)
		out[i] = view{instance: uint32(i + 1), name: f + "/", nodeType: nodeCollection}
	}
	out[0].nodeType = nodeOrganizational
	for _, f := range paths[1:] {
		parent := &out[ids[folderOf(f)]-1]
		parent.subs = append(parent.subs, object.DeviceObjectReference{Object: bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeStructuredView, Instance: ids[f]}})
		parent.annotations = append(parent.annotations, f[strings.LastIndex(f, "/")+1:])
	}
	for _, p := range points {
		v := &out[ids[folderOf(p.Path)]-1]
		v.subs = append(v.subs, object.DeviceObjectReference{Object: bacnet.ObjectIdentifier{Type: objectTypes[p.ObjectType].t, Instance: p.Instance}})
		v.annotations = append(v.annotations, p.Path[strings.LastIndex(p.Path, "/")+1:])
	}
	return out
}
