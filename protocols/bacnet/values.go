// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// text is a character string's text.
func text(v gobacnet.ApplicationValue) (string, bool) {
	if v.Kind != gobacnet.ValueCharacterString {
		return "", false
	}
	s, err := v.Character.Text()
	if err != nil {
		return v.Character.Value, true
	}
	return s, true
}

func charString(s string) gobacnet.ApplicationValue {
	return gobacnet.ApplicationValue{Kind: gobacnet.ValueCharacterString, Character: gobacnet.CharacterString{Encoding: gobacnet.CharacterEncodingUTF8, Value: s}}
}

// valueOf is a read value as the item's wire type gives it, by the value's own kind. NULL — a relinquished
// priority-array slot — reads as null. json gives any value (a list, a structure, a schedule) as JSON; datetime a
// date and time; bytes an octet string; string a character string, a date, a time or an object. A value of another
// kind than the wire type (text where a number was asked for) is false: the point reads bad.
func valueOf(p point, v gobacnet.ApplicationValue, w pb.WireType) (any, bool) {
	if w == pb.WireType_JSON {
		x, err := jsonOf(p, v)
		return x, err == nil
	}
	if v.Kind == gobacnet.ValueNull {
		return nil, true
	}
	switch w {
	case pb.WireType_STRING:
		switch v.Kind {
		case gobacnet.ValueCharacterString:
			s, _ := text(v)
			return s, true
		case gobacnet.ValueDate:
			return dateText(v.Date), true
		case gobacnet.ValueTime:
			return timeText(v.Time), true
		case gobacnet.ValueObjectID:
			return objectText(v.ObjectID), true
		}
		return nil, false
	case pb.WireType_BYTES:
		if v.Kind == gobacnet.ValueOctetString {
			return append([]byte(nil), v.OctetString...), true
		}
		return nil, false
	case pb.WireType_DATETIME:
		t, err := clockOf(v)
		if err != nil {
			return nil, false
		}
		return t.Format(time.RFC3339Nano), true
	}
	var f float64
	switch v.Kind {
	case gobacnet.ValueBoolean:
		if v.Boolean {
			f = 1
		}
	case gobacnet.ValueUnsigned:
		f = float64(v.Unsigned)
	case gobacnet.ValueSigned:
		f = float64(v.Signed)
	case gobacnet.ValueReal:
		f = float64(v.Real)
	case gobacnet.ValueDouble:
		f = v.Double
	case gobacnet.ValueEnumerated:
		f = float64(v.Enumerated)
	default:
		return nil, false
	}
	switch w {
	case pb.WireType_BOOL:
		// A binary present-value is an enumeration: inactive 0, active 1.
		return f != 0, true
	case pb.WireType_UINT32, pb.WireType_UINT64:
		switch v.Kind {
		case gobacnet.ValueUnsigned:
			return v.Unsigned, true
		case gobacnet.ValueEnumerated:
			return uint64(v.Enumerated), true
		}
		return uint64(math.Max(f, 0)), true
	case pb.WireType_INT32, pb.WireType_INT64:
		if v.Kind == gobacnet.ValueSigned {
			return v.Signed, true
		}
		return int64(f), true
	}
	return f, true
}

// number is a written value as a float, for the range checks.
func number(v any) (float64, error) {
	switch x := v.(type) {
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case float64:
		return x, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

// encode is a written value as BACnet carries it: as the datatype the device last answered for the point (kind), else
// as the wire type says (a bool as the enumeration a binary present value is, a boolean elsewhere). json is a value
// in the form a read gives it (a schedule, a list, a structure).
func encode(p point, w pb.WireType, kind gobacnet.ValueKind, known bool, v any) (gobacnet.ApplicationValue, error) {
	switch w {
	case pb.WireType_JSON:
		switch v.(type) {
		case map[string]any, []any:
			return fromJSON(p, v, kind, known)
		}
		if !known {
			return valueFromTyped(v)
		}
		return plainValue(v, kind)
	case pb.WireType_STRING:
		s, ok := v.(string)
		if !ok {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not text", v)
		}
		if known {
			switch kind {
			case gobacnet.ValueDate:
				d, err := parseDate(s)
				return gobacnet.DateValue(d), err
			case gobacnet.ValueTime:
				t, err := parseTime(s)
				return gobacnet.TimeValue(t), err
			case gobacnet.ValueObjectID:
				id, err := parseObject(s)
				return gobacnet.ObjectIDValue(id), err
			}
		}
		return charString(s), nil
	case pb.WireType_BYTES:
		b, ok := v.([]byte)
		if !ok {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not bytes", v)
		}
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueOctetString, OctetString: b}, nil
	case pb.WireType_DATETIME:
		t, err := timeOf(v)
		if err != nil {
			return gobacnet.ApplicationValue{}, err
		}
		dt := dateTimeOf(t)
		switch {
		case known && kind == gobacnet.ValueDate:
			return gobacnet.DateValue(dt.Date), nil
		case known && kind == gobacnet.ValueTime:
			return gobacnet.TimeValue(dt.Time), nil
		}
		return gobacnet.EncodeDateTime(dt), nil
	case pb.WireType_BOOL:
		b, err := drv.Truthy(v)
		if err != nil {
			return gobacnet.ApplicationValue{}, err
		}
		v = map[bool]float64{true: 1, false: 0}[b]
	}
	f, err := number(v)
	if err != nil {
		return gobacnet.ApplicationValue{}, err
	}
	switch w {
	case pb.WireType_UINT32:
		if f < 0 || f > math.MaxUint32 {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v does not fit an unsigned", v)
		}
	case pb.WireType_INT32:
		if f < math.MinInt32 || f > math.MaxInt32 {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v does not fit a signed", v)
		}
	}
	if !known {
		switch w {
		case pb.WireType_BOOL:
			kind = gobacnet.ValueBoolean
			if binary(p.object.Type) && (p.isPresentValue() || p.prop.Identifier == gobacnet.PropertyRelinquishDefault) {
				kind = gobacnet.ValueEnumerated
			}
		case pb.WireType_UINT32, pb.WireType_UINT64:
			kind = gobacnet.ValueUnsigned
		case pb.WireType_INT32, pb.WireType_INT64:
			kind = gobacnet.ValueSigned
		case pb.WireType_FLOAT32:
			kind = gobacnet.ValueReal
		default:
			kind = gobacnet.ValueDouble
		}
	}
	switch v.(type) {
	case uint64, int64:
	default:
		v = f
	}
	return plainValue(v, kind)
}

// plainValue is a number, bool, text or null as a value of the given kind.
func plainValue(v any, kind gobacnet.ValueKind) (gobacnet.ApplicationValue, error) {
	if v == nil {
		return gobacnet.NullValue(), nil
	}
	if s, ok := v.(string); ok {
		switch kind {
		case gobacnet.ValueDate:
			d, err := parseDate(s)
			return gobacnet.DateValue(d), err
		case gobacnet.ValueTime:
			t, err := parseTime(s)
			return gobacnet.TimeValue(t), err
		case gobacnet.ValueObjectID:
			id, err := parseObject(s)
			return gobacnet.ObjectIDValue(id), err
		}
		return charString(s), nil
	}
	f, err := number(v)
	if err != nil {
		return gobacnet.ApplicationValue{}, err
	}
	switch kind {
	case gobacnet.ValueBoolean:
		return gobacnet.BoolValue(f != 0), nil
	case gobacnet.ValueEnumerated:
		if f < 0 || f > math.MaxUint32 || f != math.Trunc(f) {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not an enumeration value", v)
		}
		return gobacnet.EnumValue(uint32(f)), nil
	case gobacnet.ValueUnsigned:
		if u, ok := v.(uint64); ok {
			return gobacnet.UnsignedValue(u), nil
		}
		if f < 0 || f != math.Trunc(f) {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not an unsigned", v)
		}
		return gobacnet.UnsignedValue(uint64(f)), nil
	case gobacnet.ValueSigned:
		if i, ok := v.(int64); ok {
			return gobacnet.SignedValue(i), nil
		}
		if f != math.Trunc(f) {
			return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not a whole number", v)
		}
		return gobacnet.SignedValue(int64(f)), nil
	case gobacnet.ValueReal:
		return gobacnet.RealValue(float32(f)), nil
	case gobacnet.ValueDouble:
		return gobacnet.DoubleValue(f), nil
	}
	return gobacnet.ApplicationValue{}, fmt.Errorf("the property holds a %s: write it as json", kindName(kind))
}

func kindName(k gobacnet.ValueKind) string {
	switch k {
	case gobacnet.ValueOctetString:
		return "octet string"
	case gobacnet.ValueBitString:
		return "bit string"
	case gobacnet.ValueDate:
		return "date"
	case gobacnet.ValueTime:
		return "time"
	case gobacnet.ValueObjectID:
		return "object identifier"
	case gobacnet.ValueConstructed:
		return "list or structure"
	case gobacnet.ValueCharacterString:
		return "character string"
	}
	return fmt.Sprintf("value of kind %d", k)
}

// ── dates and times ──────────────────────────────────────────────────────────────────────────────────────────────

const unspecified = 0xFF

var weekdays = []string{"", "mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// dateText is a BACnet date as text: "2026-11-19", with * for an unspecified part ("*-12-25", every Christmas) and the
// weekday after a date that does not fix it ("*-*-* mon").
func dateText(d gobacnet.Date) string {
	part := func(v uint8, n int, base int) string {
		if v == unspecified {
			return "*"
		}
		return fmt.Sprintf("%0*d", n, int(v)+base)
	}
	s := part(d.Year, 4, 1900) + "-" + part(d.Month, 2, 0) + "-" + part(d.Day, 2, 0)
	fixed := d.Year != unspecified && d.Month >= 1 && d.Month <= 12 && d.Day >= 1 && d.Day <= 31
	if !fixed && d.Weekday >= 1 && d.Weekday <= 7 {
		s += " " + weekdays[d.Weekday]
	}
	return s
}

// parseDate reads a date as dateText writes it. A month may be 13 (odd months) or 14 (even), a day 32 (the last of
// the month), 33 (odd days) or 34 (even days).
func parseDate(s string) (gobacnet.Date, error) {
	bad := fmt.Errorf("%q is not a date (2026-11-19, *-12-25 or *-*-* mon)", s)
	head, wd, _ := strings.Cut(strings.TrimSpace(strings.ToLower(s)), " ")
	parts := strings.Split(head, "-")
	if len(parts) != 3 {
		return gobacnet.Date{}, bad
	}
	num := func(p string, lo, hi int) (int, bool) {
		if p == "*" {
			return -1, true
		}
		n, err := strconv.Atoi(p)
		return n, err == nil && n >= lo && n <= hi
	}
	y, ok1 := num(parts[0], 1900, 2154)
	m, ok2 := num(parts[1], 1, 14)
	day, ok3 := num(parts[2], 1, 34)
	if !ok1 || !ok2 || !ok3 {
		return gobacnet.Date{}, bad
	}
	field := func(n, base int) uint8 {
		if n < 0 {
			return unspecified
		}
		return uint8(n - base)
	}
	d := gobacnet.Date{Year: field(y, 1900), Month: field(m, 0), Day: field(day, 0), Weekday: unspecified}
	if wd != "" {
		i := indexOf(weekdays, wd)
		if i < 1 {
			return gobacnet.Date{}, bad
		}
		d.Weekday = uint8(i)
	} else if d.Year != unspecified && d.Month <= 12 && d.Day <= 31 {
		t := time.Date(1900+int(d.Year), time.Month(d.Month), int(d.Day), 0, 0, 0, 0, time.UTC)
		if t.Day() != int(d.Day) {
			return gobacnet.Date{}, bad
		}
		d.Weekday = uint8((int(t.Weekday())+6)%7 + 1)
	}
	return d, nil
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// timeText is a BACnet time as text: 08:00:00.00, * for an unspecified part.
func timeText(t gobacnet.Time) string {
	part := func(v uint8) string {
		if v == unspecified {
			return "*"
		}
		return fmt.Sprintf("%02d", v)
	}
	return part(t.Hour) + ":" + part(t.Minute) + ":" + part(t.Second) + "." + part(t.Hundredths)
}

// parseTime reads a time: 08:00, 08:00:30 or 08:00:30.50, * for an unspecified part.
func parseTime(s string) (gobacnet.Time, error) {
	bad := fmt.Errorf("%q is not a time (08:00, 08:00:30 or 08:00:30.50)", s)
	hms, cs, _ := strings.Cut(strings.TrimSpace(s), ".")
	parts := strings.Split(hms, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return gobacnet.Time{}, bad
	}
	if cs != "" {
		parts = append(parts, cs)
	}
	limits := []int{23, 59, 59, 99}
	var out [4]uint8
	for i, p := range parts {
		if p == "*" {
			out[i] = unspecified
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > limits[i] {
			return gobacnet.Time{}, bad
		}
		out[i] = uint8(n)
	}
	return gobacnet.Time{Hour: out[0], Minute: out[1], Second: out[2], Hundredths: out[3]}, nil
}

// clockOf is a date-time value as a time: a BACnetDateTime, a date (its midnight), in the gateway's time zone.
func clockOf(v gobacnet.ApplicationValue) (time.Time, error) {
	var dt gobacnet.DateTime
	switch v.Kind {
	case gobacnet.ValueDate:
		dt.Date = v.Date
	case gobacnet.ValueConstructed:
		var err error
		if dt, err = gobacnet.DecodeDateTime(v); err != nil {
			return time.Time{}, err
		}
	default:
		return time.Time{}, errors.New("not a date and time")
	}
	return timeOfDateTime(dt, time.Local)
}

// timeOfDateTime is a fully specified BACnetDateTime in a time zone.
func timeOfDateTime(dt gobacnet.DateTime, loc *time.Location) (time.Time, error) {
	d, t := dt.Date, dt.Time
	if d.Year == unspecified || d.Month < 1 || d.Month > 12 || d.Day < 1 || d.Day > 31 {
		return time.Time{}, errors.New("the date is not fully specified")
	}
	hh, mm, ss, cc := int(t.Hour), int(t.Minute), int(t.Second), int(t.Hundredths)
	for _, x := range []*int{&hh, &mm, &ss, &cc} {
		if *x == unspecified {
			*x = 0
		}
	}
	return time.Date(1900+int(d.Year), time.Month(d.Month), int(d.Day), hh, mm, ss, cc*int(10*time.Millisecond), loc), nil
}

// dateTimeOf is a time as a BACnetDateTime, in its own time zone.
func dateTimeOf(t time.Time) gobacnet.DateTime {
	return gobacnet.DateTime{
		Date: gobacnet.Date{Year: uint8(t.Year() - 1900), Month: uint8(t.Month()), Day: uint8(t.Day()), Weekday: uint8((int(t.Weekday())+6)%7 + 1)},
		Time: gobacnet.Time{Hour: uint8(t.Hour()), Minute: uint8(t.Minute()), Second: uint8(t.Second()), Hundredths: uint8(t.Nanosecond() / int(10*time.Millisecond))},
	}
}

// timeOf is a written date-time: ISO text, or milliseconds since the epoch.
func timeOf(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", time.DateOnly} {
			if t, err := time.ParseInLocation(layout, strings.TrimSpace(x), time.Local); err == nil {
				return t, nil
			}
		}
		return time.Time{}, fmt.Errorf("%q is not a date and time (2026-11-19T08:00:00Z)", x)
	case float64:
		return time.UnixMilli(int64(x)).Local(), nil
	case int64:
		return time.UnixMilli(x).Local(), nil
	case uint64:
		return time.UnixMilli(int64(x)).Local(), nil
	}
	return time.Time{}, errors.New("a date and time is ISO text or milliseconds since 1970")
}

// ── values as JSON ───────────────────────────────────────────────────────────────────────────────────────────────

// plainOf is a primitive value as plain JSON: null, a bool, a number, text; an octet string as hex, a bit string as
// bools, a date, time or object as text. A constructed value is given in the typed form (typedOf).
func plainOf(v gobacnet.ApplicationValue) any {
	switch v.Kind {
	case gobacnet.ValueNull:
		return nil
	case gobacnet.ValueBoolean:
		return v.Boolean
	case gobacnet.ValueUnsigned:
		return v.Unsigned
	case gobacnet.ValueSigned:
		return v.Signed
	case gobacnet.ValueReal:
		return float64(v.Real)
	case gobacnet.ValueDouble:
		return v.Double
	case gobacnet.ValueEnumerated:
		return uint64(v.Enumerated)
	case gobacnet.ValueCharacterString:
		s, _ := text(v)
		return s
	case gobacnet.ValueOctetString:
		return hex.EncodeToString(v.OctetString)
	case gobacnet.ValueBitString:
		return bitsOf(v.BitString)
	case gobacnet.ValueDate:
		return dateText(v.Date)
	case gobacnet.ValueTime:
		return timeText(v.Time)
	case gobacnet.ValueObjectID:
		return objectText(v.ObjectID)
	}
	return typedOf(v)
}

// typedOf is any value in the typed JSON form, which writes back as it read: null, a bool, text and a real as
// themselves; every other primitive as {"unsigned": 5}, {"signed": -2}, {"double": 1.5}, {"enumerated": 1},
// {"octets": "0a1b"}, {"bits": [true, false]}, {"date": "2026-11-19"}, {"time": "08:00:00.00"},
// {"object": "analog-value,1"}; a sequence as an array; a context-tagged element as {"[n]": value}, and a
// context-tagged primitive the device did not type as {"[n]": {"raw": "0a"}}.
func typedOf(v gobacnet.ApplicationValue) any {
	switch v.Kind {
	case gobacnet.ValueNull, gobacnet.ValueBoolean, gobacnet.ValueCharacterString:
		return plainOf(v)
	case gobacnet.ValueReal:
		return float64(v.Real)
	case gobacnet.ValueUnsigned:
		return map[string]any{"unsigned": v.Unsigned}
	case gobacnet.ValueSigned:
		return map[string]any{"signed": v.Signed}
	case gobacnet.ValueDouble:
		return map[string]any{"double": v.Double}
	case gobacnet.ValueEnumerated:
		return map[string]any{"enumerated": v.Enumerated}
	case gobacnet.ValueOctetString:
		return map[string]any{"octets": hex.EncodeToString(v.OctetString)}
	case gobacnet.ValueBitString:
		return map[string]any{"bits": bitsOf(v.BitString)}
	case gobacnet.ValueDate:
		return map[string]any{"date": dateText(v.Date)}
	case gobacnet.ValueTime:
		return map[string]any{"time": timeText(v.Time)}
	case gobacnet.ValueObjectID:
		return map[string]any{"object": objectText(v.ObjectID)}
	case gobacnet.ValueContext:
		return map[string]any{"raw": hex.EncodeToString(v.OctetString)}
	}
	out := make([]any, len(v.Elements))
	for i, el := range v.Elements {
		out[i] = elementOf(el)
	}
	return out
}

func elementOf(el gobacnet.Element) any {
	if el.Context {
		return map[string]any{fmt.Sprintf("[%d]", el.TagNumber): typedOf(el.Value)}
	}
	return typedOf(el.Value)
}

// valueFromTyped is a value written in the typed form (typedOf); a bare number is a real.
func valueFromTyped(x any) (gobacnet.ApplicationValue, error) {
	switch v := x.(type) {
	case nil:
		return gobacnet.NullValue(), nil
	case bool:
		return gobacnet.BoolValue(v), nil
	case string:
		return charString(v), nil
	case float64:
		return gobacnet.RealValue(float32(v)), nil
	case int64:
		return gobacnet.SignedValue(v), nil
	case uint64:
		return gobacnet.UnsignedValue(v), nil
	case []any:
		els := make([]gobacnet.Element, len(v))
		for i, e := range v {
			el, err := elementFromTyped(e)
			if err != nil {
				return gobacnet.ApplicationValue{}, err
			}
			els[i] = el
		}
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueConstructed, Elements: els}, nil
	case map[string]any:
		if len(v) != 1 {
			return gobacnet.ApplicationValue{}, fmt.Errorf("a typed value has one key (unsigned, signed, double, enumerated, octets, bits, date, time, object, raw): %v", v)
		}
		for k, inner := range v {
			return typedPrimitive(k, inner)
		}
	}
	return gobacnet.ApplicationValue{}, fmt.Errorf("%v is not a BACnet value", x)
}

func typedPrimitive(k string, inner any) (gobacnet.ApplicationValue, error) {
	str, _ := inner.(string)
	f, ferr := number(inner)
	whole := func() (float64, error) {
		if ferr != nil || f != math.Trunc(f) {
			return 0, fmt.Errorf("%s takes a whole number (%v)", k, inner)
		}
		return f, nil
	}
	switch k {
	case "unsigned":
		n, err := whole()
		if err != nil || n < 0 {
			return gobacnet.ApplicationValue{}, fmt.Errorf("unsigned takes a whole number from 0 (%v)", inner)
		}
		return gobacnet.UnsignedValue(uint64(n)), nil
	case "signed":
		n, err := whole()
		return gobacnet.SignedValue(int64(n)), err
	case "enumerated":
		n, err := whole()
		if err != nil || n < 0 || n > math.MaxUint32 {
			return gobacnet.ApplicationValue{}, fmt.Errorf("enumerated takes a whole number from 0 (%v)", inner)
		}
		return gobacnet.EnumValue(uint32(n)), nil
	case "real":
		return gobacnet.RealValue(float32(f)), ferr
	case "double":
		return gobacnet.DoubleValue(f), ferr
	case "octets":
		b, err := hex.DecodeString(str)
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueOctetString, OctetString: b}, err
	case "raw":
		b, err := hex.DecodeString(str)
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueContext, OctetString: b}, err
	case "bits":
		bits, err := boolList(inner)
		return gobacnet.ApplicationValue{Kind: gobacnet.ValueBitString, BitString: bitString(bits)}, err
	case "date":
		d, err := parseDate(str)
		return gobacnet.DateValue(d), err
	case "time":
		t, err := parseTime(str)
		return gobacnet.TimeValue(t), err
	case "object":
		id, err := parseObject(str)
		return gobacnet.ObjectIDValue(id), err
	}
	return gobacnet.ApplicationValue{}, fmt.Errorf("%q is not a BACnet value type", k)
}

func elementFromTyped(x any) (gobacnet.Element, error) {
	if m, ok := x.(map[string]any); ok && len(m) == 1 {
		for k, inner := range m {
			if strings.HasPrefix(k, "[") && strings.HasSuffix(k, "]") {
				n, err := strconv.ParseUint(k[1:len(k)-1], 10, 8)
				if err != nil {
					return gobacnet.Element{}, fmt.Errorf("%q is not a context tag ([0] to [254])", k)
				}
				v, err := valueFromTyped(inner)
				return gobacnet.Element{Context: true, TagNumber: uint8(n), Value: v}, err
			}
		}
	}
	v, err := valueFromTyped(x)
	return gobacnet.Element{Value: v}, err
}

func boolList(x any) ([]bool, error) {
	l, ok := x.([]any)
	if !ok {
		return nil, fmt.Errorf("%v is not a list of bools", x)
	}
	out := make([]bool, len(l))
	for i, b := range l {
		if out[i], ok = b.(bool); !ok {
			return nil, fmt.Errorf("%v is not a list of bools", x)
		}
	}
	return out, nil
}

// bitsOf is a bit string as bools, bit 0 first.
func bitsOf(b gobacnet.BitString) []bool {
	n := len(b.Bytes)*8 - int(b.UnusedBits)
	out := make([]bool, max(n, 0))
	for i := range out {
		out[i] = b.Bytes[i/8]&(0x80>>(i%8)) != 0
	}
	return out
}

func bitString(bits []bool) gobacnet.BitString {
	b := gobacnet.BitString{Bytes: make([]byte, (len(bits)+7)/8)}
	for i, on := range bits {
		if on {
			b.Bytes[i/8] |= 0x80 >> (i % 8)
		}
	}
	if r := len(bits) % 8; r != 0 {
		b.UnusedBits = uint8(8 - r)
	}
	return b
}
