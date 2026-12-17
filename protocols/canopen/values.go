// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/timestamp"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// dataType is a point's CANopen data type (a RECORD is its bytes, as a DOMAIN).
func dataType(p point) (canopen.DataType, error) {
	if p.dataType == "RECORD" {
		return canopen.ParseDataType("DOMAIN")
	}
	return canopen.ParseDataType(p.dataType)
}

// field is the bytes a point's value takes in a frame or an SDO answer (from its byte; one element, or the rest of
// the data for a variable-length type), or false when the data is too short for it.
func field(p point, data []byte, i int) ([]byte, bool) {
	start := p.byteOffset
	size := typeBytes[p.dataType]
	if size == 0 {
		if start > len(data) {
			return nil, false
		}
		return data[start:], true
	}
	if p.dataType == "BOOLEAN" && p.positioned {
		size = 1
	}
	start += i * size
	if start+size > len(data) {
		return nil, false
	}
	return data[start : start+size], true
}

// decoded is one value of a point's data type from its bytes: what canopen.Decode gives, a TIME_OF_DAY as a time and a
// TIME_DIFFERENCE as a duration.
func decoded(p point, b []byte) (any, error) {
	switch p.dataType {
	case "TIME_OF_DAY":
		t, err := timestamp.ParseTimeOfDay(b)
		if err != nil {
			return nil, err
		}
		return t.Time(), nil
	case "TIME_DIFFERENCE":
		d, err := timestamp.ParseTimeDifference(b)
		if err != nil {
			return nil, err
		}
		return time.Duration(d.Days)*24*time.Hour + time.Duration(d.Ms)*time.Millisecond, nil
	}
	t, err := dataType(p)
	if err != nil {
		return nil, err
	}
	return canopen.Decode(t, b)
}

// wireValue is the bytes of a frame or an SDO answer as the point's wire type.
func wireValue(p point, data []byte) (any, error) {
	n := max(p.elements, 1)
	out := make([]any, n)
	for i := range out {
		b, ok := field(p, data, i)
		if !ok {
			return nil, errors.New("the data is too short for the point")
		}
		var x any
		if p.dataType == "BOOLEAN" && p.positioned {
			x = b[0]&(1<<p.bitOffset) != 0
		} else {
			var err error
			if x, err = decoded(p, b); err != nil {
				return nil, err
			}
		}
		v, err := scalarValue(p.wire, x)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	if p.elements > 1 {
		return out, nil
	}
	return out[0], nil
}

// scalarValue is a decoded CANopen value (bool, int64, uint64, float32/64, string, []byte, time.Time, time.Duration) as
// a wire type. A time is ms since 1970 as a number, RFC 3339 as a string; a duration is ms.
func scalarValue(w pb.WireType, x any) (any, error) {
	switch v := x.(type) {
	case time.Time:
		switch w {
		case pb.WireType_DATETIME, pb.WireType_STRING:
			return v.UTC().Format(time.RFC3339Nano), nil
		case pb.WireType_INT64:
			return v.UnixMilli(), nil
		case pb.WireType_UINT64:
			return uint64(max(v.UnixMilli(), 0)), nil
		}
		return nil, fmt.Errorf("a time is not read as %s", strings.ToLower(w.String()))
	case time.Duration:
		x = v.Milliseconds()
	}
	var f float64
	numeric := true
	switch v := x.(type) {
	case bool:
		if v {
			f = 1
		}
	case int64:
		f = float64(v)
	case uint64:
		f = float64(v)
	case float32:
		f = float64(v)
	case float64:
		f = v
	default:
		numeric = false
	}
	switch w {
	case pb.WireType_BOOL:
		if numeric {
			return f != 0, nil
		}
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		if v, ok := x.(int64); ok {
			return v, nil
		}
		if numeric {
			return int64(f), nil
		}
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
		if v, ok := x.(uint64); ok {
			return v, nil
		}
		if numeric {
			return uint64(f), nil
		}
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		if numeric {
			return f, nil
		}
	case pb.WireType_STRING:
		switch v := x.(type) {
		case string:
			return v, nil
		case []byte:
			return string(v), nil
		}
	case pb.WireType_BYTES:
		switch v := x.(type) {
		case []byte:
			return slices.Clone(v), nil
		case string:
			return []byte(v), nil
		}
	}
	return nil, fmt.Errorf("not read as %s", strings.ToLower(w.String()))
}

// The NMT states a heartbeat or node guarding says and the NMT commands, by the names a point reads and writes them as.
var (
	states   = map[uint8]string{0x00: "BOOTED_UP", 0x04: "STOPPED", 0x05: "OPERATIONAL", 0x7F: "PRE_OPERATIONAL", 0xFF: "UNKNOWN"}
	commands = map[uint8]string{0x01: "START", 0x02: "STOP", 0x80: "PRE_OPERATIONAL", 0x81: "RESET_NODE", 0x82: "RESET_COMMUNICATION"}
)

// codeValue is a state or code as the wire type: the object (with the node it is of), its name, or its number.
func codeValue(w pb.WireType, code uint64, name string, object map[string]any) any {
	switch w {
	case pb.WireType_JSON:
		return object
	case pb.WireType_STRING:
		return name
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		return int64(code)
	}
	return code
}

// stateValue is a heartbeat's, node guarding's or NMT command's {state, node} as the wire type.
func stateValue(p point, state, node uint8) any {
	names := commands
	if p.kind != kindNMT {
		names = states
	}
	name, ok := names[state]
	if !ok {
		name = strconv.Itoa(int(state))
	}
	return codeValue(p.wire, uint64(state), name, map[string]any{"state": state, "node": node})
}

// named is a written name or code from a table (its name, its code, or {key: code}).
func named(x any, table map[uint8]string, key, what string) (uint8, error) {
	switch v := x.(type) {
	case string:
		name := strings.ToUpper(strings.TrimSpace(v))
		for code, n := range table {
			if n == name {
				return code, nil
			}
		}
	case int64:
		if _, ok := table[uint8(v)]; ok && v >= 0 && v <= 255 {
			return uint8(v), nil
		}
	case uint64:
		if _, ok := table[uint8(v)]; ok && v <= 255 {
			return uint8(v), nil
		}
	case float64:
		if _, ok := table[uint8(v)]; ok && v >= 0 && v <= 255 && v == float64(uint8(v)) {
			return uint8(v), nil
		}
	case map[string]any:
		if f, ok := v[key].(float64); ok {
			return named(f, table, key, what)
		}
	}
	names := make([]string, 0, len(table))
	for _, n := range table {
		names = append(names, n)
	}
	slices.Sort(names)
	return 0, fmt.Errorf("%s is %s or its code, not %v", what, strings.Join(names, ", "), x)
}

// command is a written NMT command's code (its name, its code, or {state: code}).
func command(x any) (uint8, error) {
	return named(x, commands, "state", "an NMT command")
}

// asTime is a written time: ms since 1970, RFC 3339, "now" or "" (the gateway's clock).
func asTime(x any) (time.Time, error) {
	switch v := x.(type) {
	case int64:
		return time.UnixMilli(v), nil
	case uint64:
		return time.UnixMilli(int64(v)), nil
	case float64:
		return time.UnixMilli(int64(v)), nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" || strings.EqualFold(s, "now") {
			return time.Now(), nil
		}
		return time.Parse(time.RFC3339Nano, s)
	case map[string]any:
		if t, ok := v["time"]; ok {
			return asTime(t)
		}
	}
	return time.Time{}, fmt.Errorf("a time is ms since 1970, RFC 3339 or \"now\", not %v", x)
}

// byteList is a JSON list of byte values (0 to 255) as bytes.
func byteList(list []any) ([]byte, error) {
	out := make([]byte, len(list))
	for i, x := range list {
		f, ok := x.(float64)
		if !ok || f < 0 || f > 255 || f != float64(uint8(f)) {
			return nil, fmt.Errorf("bytes are written as their values, 0 to 255, not %v", x)
		}
		out[i] = uint8(f)
	}
	return out, nil
}

// encoded is a written value's bytes as the point's data type: each element in a row.
func encoded(p point, x any) ([]byte, error) {
	values := []any{x}
	if p.elements > 1 {
		list, ok := x.([]any)
		if !ok || len(list) != p.elements {
			return nil, fmt.Errorf("%d values in a row are written from a list of %d values", p.elements, p.elements)
		}
		values = list
	}
	var out []byte
	for _, v := range values {
		b, err := encodedOne(p, v)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

func encodedOne(p point, v any) ([]byte, error) {
	if list, ok := v.([]any); ok && (p.dataType == "OCTET_STRING" || p.dataType == "RECORD") {
		b, err := byteList(list)
		if err != nil {
			return nil, err
		}
		v = b
	}
	switch p.dataType {
	case "TIME_OF_DAY":
		t, err := asTime(v)
		if err != nil {
			return nil, err
		}
		d, err := timestamp.FromTime(t)
		if err != nil {
			return nil, err
		}
		b := d.Bytes()
		return b[:], nil
	case "TIME_DIFFERENCE":
		ms, ok := v.(float64)
		switch n := v.(type) {
		case int64:
			ms, ok = float64(n), true
		case uint64:
			ms, ok = float64(n), true
		}
		if !ok || ms < 0 {
			return nil, fmt.Errorf("a TIME_DIFFERENCE is written in ms, not %v", v)
		}
		d, err := timestamp.FromDuration(time.Duration(ms * float64(time.Millisecond)))
		if err != nil {
			return nil, err
		}
		b := d.Bytes()
		return b[:], nil
	}
	t, err := dataType(p)
	if err != nil {
		return nil, err
	}
	switch n := v.(type) {
	case float64: // a number from JSON: as the type's own kind
		switch {
		case strings.HasPrefix(p.dataType, "UNSIGNED"):
			if n < 0 || n != float64(uint64(n)) {
				return nil, fmt.Errorf("%v is not a %s", n, strings.ToLower(p.dataType))
			}
			v = uint64(n)
		case strings.HasPrefix(p.dataType, "INTEGER"):
			if n != float64(int64(n)) {
				return nil, fmt.Errorf("%v is not a %s", n, strings.ToLower(p.dataType))
			}
			v = int64(n)
		case p.dataType == "BOOLEAN":
			v = n != 0
		}
	case int64:
		if p.dataType == "BOOLEAN" {
			v = n != 0
		}
	case uint64:
		if p.dataType == "BOOLEAN" {
			v = n != 0
		}
	}
	return canopen.Encode(t, v)
}
