// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Type is an IEC 61131-3 elementary type a protocol carries: its name as the project declares it.
type Type string

// The types the runtime hands over (modbee-plc devconfig.ts ELEM_BYTES, and STRING).
const (
	BOOL  Type = "BOOL"
	SINT  Type = "SINT"
	USINT Type = "USINT"
	BYTE  Type = "BYTE"
	INT   Type = "INT"
	UINT  Type = "UINT"
	WORD  Type = "WORD"
	DINT  Type = "DINT"
	UDINT Type = "UDINT"
	DWORD Type = "DWORD"
	LINT  Type = "LINT"
	ULINT Type = "ULINT"
	LWORD Type = "LWORD"
	REAL  Type = "REAL"
	LREAL Type = "LREAL"
	TIME  Type = "TIME"
	STR   Type = "STRING"
)

// Size is the bytes of a type in the program (0: STRING, whose size is its length + 1).
func (t Type) Size() int {
	switch t {
	case BOOL, SINT, USINT, BYTE:
		return 1
	case INT, UINT, WORD:
		return 2
	case DINT, UDINT, DWORD, REAL:
		return 4
	case LINT, ULINT, LWORD, LREAL, TIME:
		return 8
	}
	return 0
}

// Signed, Unsigned and Float: the kind of number a type is.
func (t Type) Signed() bool { return t == SINT || t == INT || t == DINT || t == LINT }
func (t Type) Unsigned() bool {
	return t == USINT || t == BYTE || t == UINT || t == WORD || t == UDINT || t == DWORD || t == ULINT || t == LWORD
}
func (t Type) Float() bool { return t == REAL || t == LREAL }

// Decode is a variable's value from the bytes the runtime sends: bool, int64 (signed integers), uint64 (unsigned
// integers and bit strings), float64 (REAL, LREAL), time.Duration (TIME), string (STRING).
func Decode(t Type, b []byte) (any, error) {
	if n := t.Size(); n > 0 && len(b) != n {
		return nil, fmt.Errorf("%s: %d octets, not %d", t, len(b), n)
	}
	switch t {
	case BOOL:
		return b[0] != 0, nil
	case SINT:
		return int64(int8(b[0])), nil
	case INT:
		return int64(int16(binary.LittleEndian.Uint16(b))), nil
	case DINT:
		return int64(int32(binary.LittleEndian.Uint32(b))), nil
	case LINT:
		return int64(binary.LittleEndian.Uint64(b)), nil
	case USINT, BYTE:
		return uint64(b[0]), nil
	case UINT, WORD:
		return uint64(binary.LittleEndian.Uint16(b)), nil
	case UDINT, DWORD:
		return uint64(binary.LittleEndian.Uint32(b)), nil
	case ULINT, LWORD:
		return binary.LittleEndian.Uint64(b), nil
	case REAL:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b))), nil
	case LREAL:
		return math.Float64frombits(binary.LittleEndian.Uint64(b)), nil
	case TIME:
		return time.Duration(int64(binary.LittleEndian.Uint64(b))), nil
	case STR:
		return string(b), nil
	}
	return nil, fmt.Errorf("no type %q", t)
}

// Encode is the bytes of a value for a variable of type t (length: a STRING's most characters), from any Go value a
// protocol has: bool, integers, floats, time.Duration, strings (numbers in them parsed), json.Number. A number out of the
// type's range is refused, never cut; a string longer than its STRING is cut to it, as the program's assignment does.
func Encode(t Type, length int, v any) ([]byte, error) {
	switch t {
	case BOOL:
		b, err := toBool(v)
		if err != nil {
			return nil, err
		}
		if b {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	case STR:
		s := fmt.Sprint(v)
		if b, ok := v.([]byte); ok {
			s = string(b)
		}
		return []byte(cut(s, length)), nil
	case TIME:
		var ns int64
		switch x := v.(type) {
		case time.Duration:
			ns = int64(x)
		default:
			f, err := toFloat(v)
			if err != nil {
				return nil, err
			}
			ns = int64(f * 1e6) // a number for a TIME is milliseconds (an OPC UA Duration)
		}
		return binary.LittleEndian.AppendUint64(nil, uint64(ns)), nil
	case REAL:
		f, err := toFloat(v)
		if err != nil {
			return nil, err
		}
		if !math.IsInf(f, 0) && !math.IsNaN(f) && math.Abs(f) > math.MaxFloat32 {
			return nil, fmt.Errorf("REAL: %v is out of range", f)
		}
		return binary.LittleEndian.AppendUint32(nil, math.Float32bits(float32(f))), nil
	case LREAL:
		f, err := toFloat(v)
		if err != nil {
			return nil, err
		}
		return binary.LittleEndian.AppendUint64(nil, math.Float64bits(f)), nil
	}
	if t.Signed() {
		i, err := toInt(v)
		if err != nil {
			return nil, err
		}
		bits := uint(t.Size() * 8)
		if bits < 64 && (i < -(1<<(bits-1)) || i > 1<<(bits-1)-1) {
			return nil, fmt.Errorf("%s: %d is out of range", t, i)
		}
		return putUint(t.Size(), uint64(i)), nil
	}
	if t.Unsigned() {
		u, err := toUint(v)
		if err != nil {
			return nil, err
		}
		bits := uint(t.Size() * 8)
		if bits < 64 && u > 1<<bits-1 {
			return nil, fmt.Errorf("%s: %d is out of range", t, u)
		}
		return putUint(t.Size(), u), nil
	}
	return nil, fmt.Errorf("no type %q", t)
}

func putUint(n int, u uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, u)
	return b[:n]
}

func toBool(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case string:
		return strconv.ParseBool(strings.TrimSpace(x))
	}
	f, err := toFloat(v)
	if err != nil {
		return false, err
	}
	return f != 0, nil
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case float32:
		return float64(x), nil
	case int:
		return float64(x), nil
	case int8:
		return float64(x), nil
	case int16:
		return float64(x), nil
	case int32:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case uint:
		return float64(x), nil
	case uint8:
		return float64(x), nil
	case uint16:
		return float64(x), nil
	case uint32:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case time.Duration:
		return float64(x) / 1e6, nil
	case interface{ Float64() (float64, error) }: // json.Number
		return x.Float64()
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	}
	return 0, fmt.Errorf("%T is not a number", v)
}

func toInt(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int8:
		return int64(x), nil
	case uint64:
		if x > math.MaxInt64 {
			return 0, fmt.Errorf("%d is out of range", x)
		}
		return int64(x), nil
	case interface{ Int64() (int64, error) }: // json.Number
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(x), 0, 64); err == nil {
			return i, nil
		}
	}
	f, err := toFloat(v)
	if err != nil {
		return 0, err
	}
	if f != math.Trunc(f) || f < math.MinInt64 || f >= math.MaxInt64 {
		return 0, fmt.Errorf("%v is not a whole number in range", f)
	}
	return int64(f), nil
}

func toUint(v any) (uint64, error) {
	switch x := v.(type) {
	case uint64:
		return x, nil
	case uint32:
		return uint64(x), nil
	case uint16:
		return uint64(x), nil
	case uint8:
		return uint64(x), nil
	case uint:
		return uint64(x), nil
	case string:
		if u, err := strconv.ParseUint(strings.TrimSpace(x), 0, 64); err == nil {
			return u, nil
		}
	}
	i, err := toInt(v)
	if err != nil {
		return 0, err
	}
	if i < 0 {
		return 0, fmt.Errorf("%d is negative", i)
	}
	return uint64(i), nil
}

// cut is s in at most length bytes (0: no limit), its first ones as the runtime keeps them when a STRING is assigned a
// longer one (IEC 61131-3 6.6.1.2.2 leaves it to the implementer); UTF-8 text is cut before a character, not in it.
func cut(s string, length int) string {
	if length <= 0 || len(s) <= length {
		return s
	}
	n := length
	if utf8.ValidString(s) {
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
	}
	return s[:n]
}
