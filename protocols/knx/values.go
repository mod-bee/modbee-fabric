// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// How a point's group value is the gateway's value, both ways: the wire types each datapoint type reads as.
//   - a switch (DPT 1) a bool; a number (DPT 5-14, 29) or scene (17) any number; text (4, 16) a string; an
//     enumeration (20, 23) its code, or its name as a string; a bit set (21, 22, 26, 30) any number, or an object of
//     the flags go-knx names from the KNX master data, in lowerCamel ({"roomHMax":true,…});
//   - a date (11.001) a datetime or '2026-10-28'; a time of day (10.001) 22:35:10 or Wed 22:35:10; a date and time
//     (19.001) a datetime or '2026-10-28T22:35:10', in the gateway's own time zone (KNX clocks keep local time);
//   - every composite type (those three too, colours, status words) an object of its fields as go-knx's dpt package
//     names them, in lowerCamel ({"r":255,"g":128,"b":1}); an enumeration inside one is its code.

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/dpt"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// addressForm is the catalog's pattern (edge-contract FIELD_PROTOCOLS 'knx'): a three-level (5/3/8 bits) or two-level
// (5/11 bits) group address without leading zeros, and a datapoint type's name.
var addressForm = regexp.MustCompile(`^([0-9]|[12][0-9]|3[01])/(` +
	`[0-7]/([0-9]|[1-9][0-9]|1[0-9]{2}|2[0-4][0-9]|25[0-5])|` +
	`([0-9]|[1-9][0-9]{1,2}|1[0-9]{3}|20[0-3][0-9]|204[0-7]))` +
	`:([A-Za-z_][A-Za-z0-9_]*)$`)

// spellings: the names an address may give a datapoint type that go-knx names otherwise - its names that an address
// cannot hold (m3/h, [3]), and the spellings other KNX tools write (Msec, Apparent).
var spellings = map[string]string{
	"DPT_TimePeriod10Msec":          "DPT_TimePeriod10MSec",
	"DPT_TimePeriod100Msec":         "DPT_TimePeriod100MSec",
	"DPT_DeltaTime10Msec":           "DPT_DeltaTime10MSec",
	"DPT_DeltaTime100Msec":          "DPT_DeltaTime100MSec",
	"DPT_Volume_m_3":                "DPT_Volume_m3",
	"DPT_DeltaVolume_m_3":           "DPT_DeltaVolume_m3",
	"DPT_FlowRate_m3h":              "DPT_FlowRate_m3/h",
	"DPT_ApparentEnergy":            "DPT_ApparantEnergy",
	"DPT_ApparentEnergy_kVAh":       "DPT_ApparantEnergy_kVAh",
	"DPT_ApparentEnergy_V64":        "DPT_ApparantEnergy_V64",
	"DPT_TempRoomSetpSetF16_3":      "DPT_TempRoomSetpSetF16[3]",
	"DPT_TempRoomSetpSetShiftF16_3": "DPT_TempRoomSetpSetShiftF16[3]",
	"DPT_TempRoomSetpSetF16_4":      "DPT_TempRoomSetpSetF16[4]",
	"DPT_TempRoomSetpSetShiftF16_4": "DPT_TempRoomSetpSetShiftF16[4]",
}

// byName: every datapoint type go-knx knows, by its name and by its other spellings.
var byName = func() map[string]*dpt.Type {
	m := map[string]*dpt.Type{}
	for _, t := range dpt.All() {
		m[t.Name] = t
	}
	for alt, name := range spellings {
		if t, ok := m[name]; ok {
			m[alt] = t
		}
	}
	return m
}()

// kind is how a datapoint type's value is carried.
type kind int

const (
	kindBool kind = iota
	kindInt
	kindUint
	kindFloat
	kindString
	kindEnum
	kindDate
	kindTimeOfDay
	kindDateTime
	kindStruct
	kindBits
)

// composites: the Go type each composite kind decodes as (go-knx's dpt package), for the fields a written object has.
var composites = map[dpt.Kind]reflect.Type{
	dpt.KindControl: reflect.TypeFor[dpt.Control](), dpt.KindStep: reflect.TypeFor[dpt.Step](),
	dpt.KindTime: reflect.TypeFor[dpt.TimeOfDay](), dpt.KindDate: reflect.TypeFor[dpt.Date](),
	dpt.KindDateTime: reflect.TypeFor[dpt.DateTime](), dpt.KindSceneControl: reflect.TypeFor[dpt.SceneControl](),
	dpt.KindRGB: reflect.TypeFor[dpt.RGB](), dpt.KindRGBW: reflect.TypeFor[dpt.RGBW](), dpt.KindXYY: reflect.TypeFor[dpt.XYY](),
	dpt.KindAccess: reflect.TypeFor[dpt.AccessData](), dpt.KindOnOffInfo: reflect.TypeFor[dpt.OnOffInfo](),
	dpt.KindVersion: reflect.TypeFor[dpt.Version](), dpt.KindSetpoints: reflect.TypeFor[dpt.RoomSetpoints](),
	dpt.KindStatusMode: reflect.TypeFor[dpt.StatusMode](), dpt.KindDoubleNibble: reflect.TypeFor[dpt.DoubleNibble](),
	dpt.KindModeNext: reflect.TypeFor[dpt.ModeNext](), dpt.KindAlarmInfo: reflect.TypeFor[dpt.AlarmInfo](),
	dpt.KindScalingSpeed: reflect.TypeFor[dpt.ScalingSpeed](), dpt.KindMeteringValue: reflect.TypeFor[dpt.MeteringValue](),
	dpt.KindMBusAddress: reflect.TypeFor[dpt.MBusAddress](), dpt.KindHSV: reflect.TypeFor[dpt.HSV](),
	dpt.KindTariffEnergy: reflect.TypeFor[dpt.TariffEnergy](), dpt.KindPriorityControl: reflect.TypeFor[dpt.PriorityControl](),
	dpt.KindDALIGearDiagnostic: reflect.TypeFor[dpt.DALIGearDiagnostic](), dpt.KindDALIDiagnostic: reflect.TypeFor[dpt.DALIDiagnostic](),
	dpt.KindCombinedPosition: reflect.TypeFor[dpt.CombinedPosition](), dpt.KindConverterStatus: reflect.TypeFor[dpt.ConverterStatus](),
	dpt.KindConverterTestResult: reflect.TypeFor[dpt.ConverterTestResult](), dpt.KindColourTransition: reflect.TypeFor[dpt.ColourTransition](),
	dpt.KindColourTemperatureControl: reflect.TypeFor[dpt.ColourTemperatureControl](), dpt.KindGeoLocation: reflect.TypeFor[dpt.GeoLocation](),
	dpt.KindLightingActuatorStatus: reflect.TypeFor[dpt.LightingActuatorStatus](), dpt.KindBlindsStatus: reflect.TypeFor[dpt.BlindsStatus](),
	dpt.KindBatteryInfo: reflect.TypeFor[dpt.BatteryInfo](), dpt.KindRelativeRGBW: reflect.TypeFor[dpt.RelativeRGBW](),
	dpt.KindRelativeRGB: reflect.TypeFor[dpt.RelativeRGB](),
}

// kindOf is how a datapoint type's value is carried, false for a kind the gateway does not carry.
func kindOf(t *dpt.Type) (kind, bool) {
	switch t.Kind {
	case dpt.KindBool:
		return kindBool, true
	case dpt.KindUnsigned, dpt.KindScene:
		return kindUint, true
	case dpt.KindBits:
		return kindBits, true
	case dpt.KindSigned:
		return kindInt, true
	case dpt.KindFloat:
		return kindFloat, true
	case dpt.KindChar, dpt.KindString:
		return kindString, true
	case dpt.KindEnum:
		return kindEnum, true
	case dpt.KindDate:
		return kindDate, true
	case dpt.KindTime:
		return kindTimeOfDay, true
	case dpt.KindDateTime:
		return kindDateTime, true
	}
	_, ok := composites[t.Kind]
	return kindStruct, ok
}

// point is a point's group address, its datapoint type, and how its value is carried; or a management point (m set).
type point struct {
	tag  string // the address as written, trimmed
	ga   knx.GroupAddress
	t    *dpt.Type
	kind kind
	m    *managed
}

func numeric(w pb.WireType) bool {
	switch w {
	case pb.WireType_INT8, pb.WireType_UINT8, pb.WireType_INT16, pb.WireType_UINT16, pb.WireType_INT32,
		pb.WireType_UINT32, pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return true
	}
	return false
}

// takes: the wire types each kind reads as.
func (k kind) takes(w pb.WireType) bool {
	switch k {
	case kindBool:
		return w == pb.WireType_BOOL
	case kindString:
		return w == pb.WireType_STRING
	case kindEnum:
		return w == pb.WireType_STRING || numeric(w)
	case kindDate, kindDateTime:
		return w == pb.WireType_DATETIME || w == pb.WireType_STRING || w == pb.WireType_JSON
	case kindTimeOfDay:
		return w == pb.WireType_STRING || w == pb.WireType_JSON
	case kindStruct:
		return w == pb.WireType_JSON
	case kindBits:
		return w == pb.WireType_JSON || numeric(w)
	}
	return numeric(w)
}

// pointOf reads a point's address with its wire type.
func pointOf(it *pb.Item) (point, error) {
	a := strings.TrimSpace(it.GetAddress())
	m := addressForm.FindStringSubmatch(a)
	if m == nil {
		if mg, ok := managedOf(a); ok {
			return managedPoint(it, a, mg)
		}
		return point{}, fmt.Errorf("%q is not a KNX group address with its datapoint type (1/2/3:DPT_Value_Temp, 1/515:DPT_Switch), "+
			"a device's DESCRIPTOR or PROPERTY (1.1.5:PROPERTY/0/11) or the INTERFACE's (INTERFACE:FEATURE/BusConnectionStatus)", it.GetAddress())
	}
	name := m[len(m)-1]
	t, ok := byName[name]
	if !ok {
		return point{}, fmt.Errorf("%s is not a KNX datapoint type (DPT_Switch, DPT_Value_Temp, DPT_Value_2_Count …)", name)
	}
	if drv.Count(it) > 1 {
		return point{}, errors.New("a KNX group address holds one value")
	}
	ga, err := knx.ParseGroupAddress(a[:len(a)-len(name)-1])
	if err != nil {
		return point{}, err
	}
	k, ok := kindOf(t)
	if !ok {
		return point{}, fmt.Errorf("%s (%s) is not a type the gateway carries", name, t.ID)
	}
	if w := it.GetWireType(); !k.takes(w) {
		return point{}, fmt.Errorf("%s (%s) is not read as %s", name, t.ID, strings.ToLower(w.String()))
	}
	if k == kindBits && it.GetWireType() == pb.WireType_JSON && flagsOf(t) == nil {
		return point{}, fmt.Errorf("%s (%s) has no named flags: read it as a number", name, t.ID)
	}
	return point{tag: a, ga: ga, t: t, kind: k}, nil
}

// lowerCamel is a Go field's name as an object's key: R → r, ValidR → validR, LDTR → ldtr.
func lowerCamel(s string) string {
	r := []rune(s)
	n := 0
	for n < len(r) && unicode.IsUpper(r[n]) {
		n++
	}
	if n > 1 && n < len(r) {
		n-- // the last capital starts the next word (HSVValue → hsvValue)
	}
	for i := range n {
		r[i] = unicode.ToLower(r[i])
	}
	return string(r)
}

var enumType = reflect.TypeFor[dpt.Enum]()

// fields is a decoded composite value as an object of its fields.
func fields(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint()
	case reflect.Float32, reflect.Float64:
		return v.Float()
	case reflect.String:
		return v.String()
	case reflect.Struct:
		if v.Type() == enumType {
			return uint64(v.Interface().(dpt.Enum).Value)
		}
		out := map[string]any{}
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				out[lowerCamel(f.Name)] = fields(v.Field(i))
			}
		}
		return out
	}
	return fmt.Sprint(v.Interface())
}

var weekdays = []string{"", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// errNoValue: a date and time the clock itself marks as not valid (its fault, no date or no time flag).
var errNoValue = errors.New("the clock marks its date and time as not valid")

// decoded is a group value as its datapoint type's Go value.
func decoded(p point, data []byte) (any, error) {
	if data == nil {
		return nil, errors.New("no value")
	}
	return p.t.Decode(data)
}

// valueOf is a group value as the item's wire type reads it.
func valueOf(p point, data []byte, w pb.WireType) (any, error) {
	v, err := decoded(p, data)
	if err != nil {
		return nil, err
	}
	if p.kind == kindBits && w == pb.WireType_JSON {
		u, _ := v.(uint64)
		obj := map[string]any{}
		for _, f := range flagsOf(p.t) {
			obj[f.key] = u&(1<<f.bit) != 0
		}
		return obj, nil
	}
	if w == pb.WireType_JSON {
		obj, ok := fields(reflect.ValueOf(v)).(map[string]any)
		if !ok {
			return nil, errors.New("not a structure")
		}
		return obj, nil
	}
	switch x := v.(type) {
	case dpt.Date:
		t := time.Date(x.Year, time.Month(x.Month), int(x.Day), 0, 0, 0, 0, time.Local)
		if w == pb.WireType_DATETIME {
			return t.Format(time.RFC3339), nil
		}
		return t.Format(time.DateOnly), nil
	case dpt.TimeOfDay:
		s := fmt.Sprintf("%02d:%02d:%02d", x.Hour, x.Minute, x.Second)
		if x.Weekday > 0 && x.Weekday < 8 {
			s = weekdays[x.Weekday] + " " + s
		}
		return s, nil
	case dpt.DateTime:
		if x.Fault || x.NoDate || x.NoTime || x.NoYear {
			return nil, errNoValue
		}
		t := time.Date(x.Year, time.Month(x.Month), int(x.Day), int(x.Hour), int(x.Minute), int(x.Second), 0, time.Local)
		if w == pb.WireType_DATETIME {
			return t.Format(time.RFC3339), nil
		}
		return t.Format("2006-01-02T15:04:05"), nil
	case dpt.Enum:
		if w == pb.WireType_STRING {
			if x.Name == "" {
				return fmt.Sprint(x.Value), nil
			}
			return x.Name, nil
		}
		return uint64(x.Value), nil
	case bool:
		return x, nil
	case string:
		return strings.TrimRight(x, "\x00"), nil
	case uint8:
		v = uint64(x)
	}
	// A value that does not fit the point is refused, never cut or wrapped: a fraction into an integer, a negative into
	// an unsigned, a count above 2^63 into a signed one.
	switch x := v.(type) {
	case uint64:
		switch w {
		case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
			return float64(x), nil
		case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
			if x > math.MaxInt64 {
				return nil, fmt.Errorf("%s value %d does not fit a signed integer", p.t, x)
			}
			return int64(x), nil
		}
		return x, nil
	case int64:
		switch w {
		case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
			return float64(x), nil
		case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
			if x < 0 {
				return nil, fmt.Errorf("%s value %d does not fit an unsigned integer", p.t, x)
			}
			return uint64(x), nil
		}
		return x, nil
	case float64:
		switch w {
		case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
			return x, nil
		case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
			n, ok := sentWhole(p, data, x)
			if !ok || n < 0 || n >= 1<<64 {
				return nil, fmt.Errorf("%s value %v does not fit an unsigned integer", p.t, x)
			}
			return uint64(n), nil
		case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
			n, ok := sentWhole(p, data, x)
			if !ok || n < -(1<<63) || n >= 1<<63 {
				return nil, fmt.Errorf("%s value %v does not fit an integer", p.t, x)
			}
			return int64(n), nil
		}
		return int64(x), nil
	}
	return nil, fmt.Errorf("%s decodes as %T", p.t, v)
}

// sentWhole is a scaled value read into an integer: the nearest whole number when it is what was sent, its bytes the same
// as the group's (5.001's 90 % goes out as 230/255 and reads 90.196: it is 90), else not (9.001's 21.7 °C).
func sentWhole(p point, data []byte, x float64) (float64, bool) {
	if x == math.Trunc(x) {
		return x, true
	}
	n := math.Round(x)
	if math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, false
	}
	g, err := encode(p, n)
	return n, err == nil && bytes.Equal(g.Data, data)
}

// number is a written value as a float, or why it is not a number.
func number(v any) (float64, error) {
	var f float64
	switch x := v.(type) {
	case int64:
		f = float64(x)
	case uint64:
		f = float64(x)
	case float64:
		f = x
	case bool:
		if x {
			f = 1
		}
	default:
		return 0, fmt.Errorf("%v is not a number", v)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%v is not a number a KNX device takes", v)
	}
	return f, nil
}

// whole is a written number as an integer of the kind's sign, or why it is not one.
func whole(p point, v any) (any, error) {
	switch x := v.(type) {
	case int64:
		if p.kind == kindInt {
			return x, nil
		}
		if x < 0 {
			return nil, fmt.Errorf("%v does not fit %s", v, p.t)
		}
		return uint64(x), nil
	case uint64:
		if p.kind == kindInt {
			if x > math.MaxInt64 {
				return nil, fmt.Errorf("%v does not fit %s", v, p.t)
			}
			return int64(x), nil
		}
		return x, nil
	}
	f, err := number(v)
	if err != nil {
		return nil, err
	}
	if f != math.Trunc(f) {
		return nil, fmt.Errorf("%v is not a whole number (%s)", v, p.t)
	}
	if p.kind == kindInt {
		if f < math.MinInt64 || f >= math.MaxInt64 {
			return nil, fmt.Errorf("%v does not fit %s", v, p.t)
		}
		return int64(f), nil
	}
	if f < 0 || f >= math.MaxUint64 {
		return nil, fmt.Errorf("%v does not fit %s", v, p.t)
	}
	return uint64(f), nil
}

// typed is a written value as the datapoint type's Go value (what go-knx encodes), or why it does not fit.
func typed(p point, v any) (any, error) {
	switch p.kind {
	case kindString:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		return s, nil
	case kindBool:
		if b, ok := v.(bool); ok {
			return b, nil
		}
		f, err := number(v)
		if err != nil {
			return nil, err
		}
		return f != 0, nil
	case kindFloat:
		return number(v)
	case kindEnum:
		if s, ok := v.(string); ok {
			return s, nil
		}
		return whole(p, v)
	case kindInt, kindUint:
		return whole(p, v)
	case kindBits:
		if obj, ok := v.(map[string]any); ok {
			return bitsOf(p, obj)
		}
		return whole(p, v)
	}
	return structOf(p, v)
}

// encode is a written value as the group's bytes, or why it does not fit the datapoint type (its range included).
func encode(p point, v any) (apdu.GroupValue, error) {
	x, err := typed(p, v)
	if err != nil {
		return apdu.GroupValue{}, err
	}
	b, err := p.t.Encode(x)
	if err != nil {
		return apdu.GroupValue{}, err
	}
	return apdu.GroupValue{Data: b, Small: p.t.Small()}, nil
}

var timeOfDayForm = regexp.MustCompile(`^(?:(Mon|Tue|Wed|Thu|Fri|Sat|Sun) )?([01]?[0-9]|2[0-3]):([0-5][0-9])(?::([0-5][0-9]))?$`)

// instant is a written date or date and time: ISO text (a date alone, or a date and time - local without an offset)
// or milliseconds since 1970.
func instant(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", time.DateOnly} {
			if t, err := time.ParseInLocation(layout, strings.TrimSpace(x), time.Local); err == nil {
				return t.In(time.Local), nil
			}
		}
		return time.Time{}, fmt.Errorf("%q is not a date (2026-10-28) or a date and time (2026-10-28T22:35:10)", x)
	case int64:
		return time.UnixMilli(x).In(time.Local), nil
	case float64:
		return time.UnixMilli(int64(x)).In(time.Local), nil
	}
	return time.Time{}, fmt.Errorf("%v is not a date and time: write ISO text or milliseconds", v)
}

// clockOf is a written date, time of day or date and time given as text (or milliseconds) as its Go value; false
// when it is an object of fields.
func clockOf(p point, v any) (any, bool, error) {
	if _, ok := v.(map[string]any); ok {
		return nil, false, nil
	}
	switch p.kind {
	case kindDate:
		t, err := instant(v)
		if err != nil {
			return nil, true, err
		}
		if t.Year() < 1990 || t.Year() > 2089 {
			return nil, true, fmt.Errorf("a KNX date is 1990 to 2089 (%d)", t.Year())
		}
		return dpt.Date{Year: t.Year(), Month: uint8(t.Month()), Day: uint8(t.Day())}, true, nil
	case kindTimeOfDay:
		s, _ := v.(string)
		m := timeOfDayForm.FindStringSubmatch(strings.TrimSpace(s))
		if m == nil {
			return nil, true, fmt.Errorf("%v is not a time of day (22:35:10, or Wed 22:35:10)", v)
		}
		var day uint8
		for i, d := range weekdays {
			if d != "" && d == m[1] {
				day = uint8(i)
			}
		}
		var h, mi, sec uint8
		_, _ = fmt.Sscan(m[2], &h)
		_, _ = fmt.Sscan(m[3], &mi)
		if m[4] != "" {
			_, _ = fmt.Sscan(m[4], &sec)
		}
		return dpt.TimeOfDay{Weekday: day, Hour: h, Minute: mi, Second: sec}, true, nil
	case kindDateTime:
		t, err := instant(v)
		if err != nil {
			return nil, true, err
		}
		if t.Year() < 1900 || t.Year() > 2155 {
			return nil, true, fmt.Errorf("a KNX date and time is 1900 to 2155 (%d)", t.Year())
		}
		dow := uint8(t.Weekday())
		if dow == 0 {
			dow = 7
		}
		return dpt.DateTime{Year: t.Year(), Month: uint8(t.Month()), Day: uint8(t.Day()), Weekday: dow,
			Hour: uint8(t.Hour()), Minute: uint8(t.Minute()), Second: uint8(t.Second()),
			NoWorkingDay: true, SummerTime: t.IsDST()}, true, nil
	}
	return nil, false, nil
}

// structOf is a written composite value as its Go value: an object with every field of the type, or for the date and
// time types their text (or milliseconds).
func structOf(p point, v any) (any, error) {
	if x, ok, err := clockOf(p, v); ok || err != nil {
		return x, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is a structure: write an object of its fields", p.t)
	}
	out := reflect.New(composites[p.t.Kind]).Elem()
	if err := setFields(out, obj); err != nil {
		return nil, fmt.Errorf("%s %w", p.t, err)
	}
	return out.Interface(), nil
}

// setFields fills a structure from an object naming each of its fields.
func setFields(s reflect.Value, obj map[string]any) error {
	var names []string
	index := map[string]int{}
	for i := range s.NumField() {
		if f := s.Type().Field(i); f.IsExported() {
			k := lowerCamel(f.Name)
			names = append(names, k)
			index[k] = i
		}
	}
	slices.Sort(names)
	for k := range obj {
		if _, ok := index[k]; !ok {
			return fmt.Errorf("has no field %q (its fields: %s)", k, strings.Join(names, ", "))
		}
	}
	if len(obj) != len(names) {
		return fmt.Errorf("is written whole: %s", strings.Join(names, ", "))
	}
	for _, k := range names {
		if err := setField(s.Field(index[k]), obj[k]); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

// setField sets one field from a written value, which must fit the field's own type.
func setField(f reflect.Value, x any) error {
	if f.Kind() == reflect.Bool {
		b, ok := x.(bool)
		if !ok {
			return fmt.Errorf("%v is not true or false", x)
		}
		f.SetBool(b)
		return nil
	}
	if f.Kind() == reflect.String {
		s, ok := x.(string)
		if !ok {
			return fmt.Errorf("%v is not text", x)
		}
		f.SetString(s)
		return nil
	}
	if f.Kind() == reflect.Struct {
		if f.Type() == enumType {
			n, err := number(x)
			if err != nil || n < 0 || n > math.MaxUint8 || n != math.Trunc(n) {
				return fmt.Errorf("%v is not an enumeration's code (0 to 255)", x)
			}
			f.Set(reflect.ValueOf(dpt.Enum{Value: uint8(n)}))
			return nil
		}
		obj, ok := x.(map[string]any)
		if !ok {
			return fmt.Errorf("%v is not an object of its fields", x)
		}
		return setFields(f, obj)
	}
	n, err := number(x)
	if err != nil {
		return err
	}
	switch f.Kind() {
	case reflect.Float32, reflect.Float64:
		f.SetFloat(n)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if n != math.Trunc(n) || f.OverflowInt(int64(n)) || n < math.MinInt64 || n >= math.MaxInt64 {
			return fmt.Errorf("%v is not a whole number the field holds", x)
		}
		f.SetInt(int64(n))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if n != math.Trunc(n) || n < 0 || n >= math.MaxUint64 || f.OverflowUint(uint64(n)) {
			return fmt.Errorf("%v is not a whole number the field holds", x)
		}
		f.SetUint(uint64(n))
		return nil
	}
	return fmt.Errorf("a %s field is not written", f.Kind())
}

// flag is one named bit of a bit set: its key in the object, and its bit (0 the least significant).
type flag struct {
	key string
	bit int
}

var flagCache sync.Map // *dpt.Type → []flag

// flagsOf is a bit set's named flags (go-knx's Type.Flags), each named as an object key; nil when none is named.
func flagsOf(t *dpt.Type) []flag {
	if f, ok := flagCache.Load(t); ok {
		return f.([]flag)
	}
	var out []flag
	used := map[string]bool{}
	for bit, name := range t.Flags {
		k := flagKey(name)
		if k == "" {
			continue
		}
		if used[k] {
			k += strconv.Itoa(bit)
		}
		used[k] = true
		out = append(out, flag{key: k, bit: bit})
	}
	flagCache.Store(t, out)
	return out
}

// flagKey is a flag's name as an object key: its words in lowerCamel ("KNX IP" → knxIP, "scene is inactive" →
// sceneIsInactive, "RoomHMax" → roomHMax).
func flagKey(name string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	var b strings.Builder
	for i, w := range words {
		r := []rune(w)
		switch {
		case i == 0 && strings.ToUpper(w) == w:
			b.WriteString(strings.ToLower(w))
		case i == 0:
			b.WriteString(lowerCamel(w))
		default:
			b.WriteRune(unicode.ToUpper(r[0]))
			b.WriteString(string(r[1:]))
		}
	}
	return b.String()
}

// bitsOf is a written object of a bit set's flags as its number: every named flag given, true or false; the bits
// no flag names are 0.
func bitsOf(p point, obj map[string]any) (uint64, error) {
	fs := flagsOf(p.t)
	names := make([]string, len(fs))
	for i, f := range fs {
		names[i] = f.key
	}
	slices.Sort(names)
	var u uint64
	for _, f := range fs {
		x, ok := obj[f.key]
		if !ok {
			return 0, fmt.Errorf("%s is written whole: %s", p.t, strings.Join(names, ", "))
		}
		b, ok := x.(bool)
		if !ok {
			return 0, fmt.Errorf("%s: %s is %v, not true or false", p.t, f.key, x)
		}
		if b {
			u |= 1 << f.bit
		}
	}
	if len(obj) != len(fs) {
		for k := range obj {
			if !slices.Contains(names, k) {
				return 0, fmt.Errorf("%s has no flag %q (its flags: %s)", p.t, k, strings.Join(names, ", "))
			}
		}
	}
	return u, nil
}

// Command: how a write acts (driver.Commander). A group value that only says to act (DPT_Reset 1.015, DPT_Ack
// 1.016, DPT_Trigger 1.017) is a Trigger; a dimming or blinds step (DPT 3), a scene number (DPT 17) and a scene's
// activation or learning (DPT 18) act with the value written. Other group values, and a device's properties, are
// values that stay.
func (Protocol) Command(it *pb.Item) drv.Command {
	p, err := pointOf(it)
	if err != nil || p.m != nil || p.t == nil {
		return drv.NotCommand
	}
	switch id := p.t.ID; {
	case id.Main == 1 && (id.Sub == 15 || id.Sub == 16 || id.Sub == 17):
		return drv.Trigger
	case id.Main == 3 || id.Main == 17 || id.Main == 18:
		return drv.Control
	}
	return drv.NotCommand
}
