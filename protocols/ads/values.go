// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-ads/adscodec"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// arrayForm: an array's type as TwinCAT writes it, ARRAY [0..9] OF INT (and ARRAY [0..9,1..3] OF INT).
var arrayForm = regexp.MustCompile(`(?i)^ARRAY\s*\[([^\]]+)\]\s*OF\s+(.+)$`)

// bounds are an array's dimensions, or none.
func bounds(typ string) (dims []adscodec.Dimension, of string, ok bool) {
	m := arrayForm.FindStringSubmatch(strings.TrimSpace(typ))
	if m == nil {
		return nil, "", false
	}
	for d := range strings.SplitSeq(m[1], ",") {
		lo, hi, found := strings.Cut(d, "..")
		a, aerr := strconv.ParseInt(strings.TrimSpace(lo), 10, 32)
		b, berr := strconv.ParseInt(strings.TrimSpace(hi), 10, 32)
		if !found || aerr != nil || berr != nil || b < a {
			return nil, "", false
		}
		dims = append(dims, adscodec.Dimension{Lower: int32(a), Length: uint32(b - a + 1)})
	}
	return dims, strings.TrimSpace(m[2]), true
}

func elementsOf(dims []adscodec.Dimension) int {
	n := 1
	for _, d := range dims {
		if n *= int(d.Length); n > math.MaxInt32 {
			return math.MaxInt32
		}
	}
	return n
}

// kinds: the elementary type an ADS data type number stands for, by which an enumeration, a subrange or another name of
// an elementary type is read without the PLC's type table.
var kinds = map[uint32]string{
	2: "INT", 3: "DINT", 4: "REAL", 5: "LREAL", 16: "SINT", 17: "USINT", 18: "UINT", 19: "UDINT", 20: "LINT", 21: "ULINT", 33: "BOOL",
}

// elementary is the elementary type (or text) a symbol is read as, "" for a structure, an array or an address.
func elementary(typ string, dataType uint32, size int) string {
	up := strings.ToUpper(typ)
	if strings.HasPrefix(up, "POINTER TO") || strings.HasPrefix(up, "REFERENCE TO") || up == "PVOID" {
		return ""
	}
	if n, err := adscodec.SizeOf(typ); err == nil && (size == 0 || n == size) {
		return typ
	}
	k := kinds[dataType]
	if n, err := adscodec.SizeOf(k); k != "" && err == nil && n == size {
		return k
	}
	return ""
}

const (
	dayText  = "2006-01-02"
	dateText = "2006-01-02T15:04:05.999999999Z"
	todText  = "15:04:05.999999999"
)

// timed: how a type's time is counted as a number: a TIME in milliseconds, its long form in nanoseconds.
func timed(typ string) time.Duration {
	if strings.HasPrefix(strings.ToUpper(typ), "L") {
		return time.Nanosecond
	}
	return time.Millisecond
}

func isDay(typ string) bool {
	up := strings.ToUpper(typ)
	return up == "DATE" || up == "LDATE" || up == "D"
}

func isTimeOfDay(typ string) bool {
	switch strings.ToUpper(typ) {
	case "TIME_OF_DAY", "TOD", "LTIME_OF_DAY", "LTOD":
		return true
	}
	return false
}

// textual: the wire types that carry text.
func textual(w pb.WireType) bool { return w == pb.WireType_STRING || w == pb.WireType_DATETIME }

// asWire is a decoded value of the type typ as the point's own type, or why it does not go into it.
func asWire(v any, typ string, w pb.WireType) (any, error) {
	switch x := v.(type) {
	case time.Duration:
		if textual(w) {
			if !isTimeOfDay(typ) {
				return nil, fmt.Errorf("a %s is a number", typ)
			}
			return time.Unix(0, 0).UTC().Add(x).Format(todText), nil
		}
		v = int64(x / timed(typ))
	case time.Time:
		if !textual(w) {
			return nil, fmt.Errorf("a %s is a date", typ)
		}
		if isDay(typ) {
			return x.Format(dayText), nil
		}
		return x.UTC().Format(dateText), nil
	case string:
		if !textual(w) {
			return nil, errors.New("it is a text")
		}
		return x, nil
	}
	return number(v, w)
}

// ranges: the numbers each whole wire type holds.
var ranges = map[pb.WireType][2]float64{
	pb.WireType_INT8: {math.MinInt8, math.MaxInt8}, pb.WireType_INT16: {math.MinInt16, math.MaxInt16},
	pb.WireType_INT32: {math.MinInt32, math.MaxInt32}, pb.WireType_INT64: {math.MinInt64, math.MaxInt64},
	pb.WireType_UINT8: {0, math.MaxUint8}, pb.WireType_UINT16: {0, math.MaxUint16}, pb.WireType_UINT32: {0, math.MaxUint32},
	pb.WireType_UINT64: {0, math.MaxUint64},
}

func signed(w pb.WireType) bool {
	return w == pb.WireType_INT8 || w == pb.WireType_INT16 || w == pb.WireType_INT32 || w == pb.WireType_INT64
}

// number is a bool or a number as the wire type w holds it: never rounded and never cut off.
func number(v any, w pb.WireType) (any, error) {
	var f float64
	switch x := v.(type) {
	case bool:
		if w == pb.WireType_BOOL {
			return x, nil
		}
		if x {
			f, v = 1, int64(1)
		} else {
			v = int64(0)
		}
	case int64:
		f = float64(x)
	case uint64:
		f = float64(x)
	case float64:
		f = x
	default:
		return nil, fmt.Errorf("%v is not a number", v)
	}
	switch w {
	case pb.WireType_BOOL:
		return f != 0, nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return f, nil
	}
	r, ok := ranges[w]
	if !ok {
		return nil, fmt.Errorf("a number is not a %s", strings.ToLower(w.String()))
	}
	if f != math.Trunc(f) || f < r[0] || f > r[1] {
		return nil, fmt.Errorf("%v does not fit a %s", v, strings.ToLower(w.String()))
	}
	switch x := v.(type) {
	case int64:
		if !signed(w) {
			return uint64(x), nil
		}
		return x, nil
	case uint64:
		if signed(w) {
			if x > math.MaxInt64 {
				return nil, fmt.Errorf("%v does not fit a %s", v, strings.ToLower(w.String()))
			}
			return int64(x), nil
		}
		return x, nil
	}
	if signed(w) {
		return int64(f), nil
	}
	return uint64(f), nil
}

// plain is a decoded value as JSON carries it: a duration as its number, a date as text, bytes as a list of numbers.
func plain(v any) any {
	switch x := v.(type) {
	case time.Duration:
		if x%time.Millisecond == 0 {
			return int64(x / time.Millisecond)
		}
		return float64(x) / float64(time.Millisecond)
	case time.Time:
		return x.UTC().Format(dateText)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	case []byte:
		out := make([]any, len(x))
		for i, b := range x {
			out[i] = int64(b)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = plain(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = plain(e)
		}
		return out
	}
	return v
}

// flat is a list with the lists in it in one row (an array of several dimensions).
func flat(v any) []any {
	list, ok := v.([]any)
	if !ok {
		return []any{v}
	}
	out := make([]any, 0, len(list))
	for _, e := range list {
		if _, more := e.([]any); more {
			out = append(out, flat(e)...)
			continue
		}
		out = append(out, e)
	}
	return out
}

// encode is a written value as the bytes of an elementary type, or why it does not fit.
func encode(typ string, v any) ([]byte, error) {
	up := strings.ToUpper(typ)
	switch {
	case strings.HasPrefix(up, "STRING"), strings.HasPrefix(up, "WSTRING"):
		if _, ok := v.(string); !ok {
			return nil, fmt.Errorf("%v is not a text", v)
		}
	case up == "BOOL", up == "BIT":
		on, err := number(v, pb.WireType_BOOL)
		if err != nil {
			return nil, err
		}
		v = on
	case up == "TIME", up == "LTIME", isTimeOfDay(typ):
		if s, ok := v.(string); ok && isTimeOfDay(typ) {
			t, err := time.Parse(todText, s)
			if err != nil {
				return nil, fmt.Errorf("%q is not a time of day (07:30:00)", s)
			}
			v = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond())
			break
		}
		n, err := number(v, pb.WireType_INT64)
		if err != nil {
			return nil, err
		}
		unit := int64(timed(typ))
		if n.(int64) > math.MaxInt64/unit || n.(int64) < math.MinInt64/unit {
			return nil, fmt.Errorf("%v does not fit a %s", v, typ)
		}
		v = time.Duration(n.(int64) * unit)
	case isDay(typ), strings.Contains(up, "DATE_AND_TIME"), up == "DT", up == "LDT":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not a date (2026-12-31)", v)
		}
		t, err := parseDate(s)
		if err != nil {
			return nil, err
		}
		v = t
	default:
		if b, ok := v.(bool); ok {
			v = int64(0)
			if b {
				v = int64(1)
			}
		}
		if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<63 && up != "REAL" && up != "LREAL" {
			v = int64(f)
		}
	}
	b, err := adscodec.EncodeValue(typ, v)
	if err != nil {
		return nil, fmt.Errorf("%v does not fit a %s", v, typ)
	}
	return b, nil
}

// Encode is a value as the octets of an elementary type or a text of a declared length (STRING(80)), as this driver writes
// it: a TIME in milliseconds, an LTIME in nanoseconds, a date or a time of day as text. It refuses what does not fit.
func Encode(typ string, v any) ([]byte, error) { return encode(typ, v) }

// Decode is the other way round, as this driver reads it: a bool, an int64, a uint64, a float64 or a text.
func Decode(typ string, b []byte) (any, error) {
	v, err := adscodec.DecodeValue(typ, b)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case time.Duration, time.Time:
		w := pb.WireType_INT64
		if isTimeOfDay(typ) {
			w = pb.WireType_STRING
		}
		if _, day := v.(time.Time); day {
			w = pb.WireType_STRING
		}
		return asWire(v, typ, w)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, errors.New("it is no number")
		}
	}
	return v, nil
}

func parseDate(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05", dayText} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a date (2026-12-31, 2026-12-31T07:30:00Z)", s)
}
