// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinetserver

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// number reads a live value (JSON: a number, a bool, or text holding one) as a float and, exactly, an int.
func number(v any) (float64, int64, bool, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, 1, true, nil
		}
		return 0, 0, true, nil
	case float64:
		return x, int64(x), x == math.Trunc(x), nil
	case int64:
		return float64(x), x, true, nil
	case uint64:
		return float64(x), int64(x), true, nil
	case int:
		return float64(x), int64(x), true, nil
	case string:
		s := strings.TrimSpace(x)
		if s == "true" || s == "false" {
			return number(s == "true")
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return float64(i), i, true, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, 0, false, fmt.Errorf("%q is not a number", x)
		}
		return f, int64(f), f == math.Trunc(f), nil
	case nil:
		return 0, 0, false, errNoValue
	}
	return 0, 0, false, fmt.Errorf("a %T is not a number", v)
}

// encode is a value as its PROFINET data type, big-endian (out of range: refused).
func encode(pnType string, v any) ([]byte, error) {
	f, i, whole, err := number(v)
	if err != nil {
		return nil, err
	}
	b := make([]byte, pnSizes[pnType])
	intIn := func(lo, hi int64) error {
		if !whole {
			f = math.Round(f)
			i = int64(f)
		}
		if f < float64(lo) || f > float64(hi) {
			return fmt.Errorf("%v is out of %s's range", v, pnType)
		}
		return nil
	}
	switch pnType {
	case "Boolean":
		if i != 0 || f != 0 {
			b[0] = 1
		}
	case "Unsigned8":
		err = intIn(0, math.MaxUint8)
		b[0] = byte(i)
	case "Integer8":
		err = intIn(math.MinInt8, math.MaxInt8)
		b[0] = byte(int8(i))
	case "Unsigned16":
		err = intIn(0, math.MaxUint16)
		binary.BigEndian.PutUint16(b, uint16(i))
	case "Integer16":
		err = intIn(math.MinInt16, math.MaxInt16)
		binary.BigEndian.PutUint16(b, uint16(int16(i)))
	case "Unsigned32":
		err = intIn(0, math.MaxUint32)
		binary.BigEndian.PutUint32(b, uint32(i))
	case "Integer32":
		err = intIn(math.MinInt32, math.MaxInt32)
		binary.BigEndian.PutUint32(b, uint32(int32(i)))
	case "Unsigned64":
		if f < 0 {
			return nil, fmt.Errorf("%v is out of %s's range", v, pnType)
		}
		u := uint64(i)
		if x, ok := v.(uint64); ok {
			u = x
		}
		binary.BigEndian.PutUint64(b, u)
	case "Integer64":
		binary.BigEndian.PutUint64(b, uint64(i))
	case "Float32":
		binary.BigEndian.PutUint32(b, math.Float32bits(float32(f)))
	case "Float64":
		binary.BigEndian.PutUint64(b, math.Float64bits(f))
	default:
		return nil, fmt.Errorf("%q is not a PROFINET data type the gateway carries", pnType)
	}
	return b, err
}

// decode is what a controller wrote, as the tag takes it: a bool for a bool tag, else a number.
func decode(pnType, dataType string, b []byte) (any, error) {
	if len(b) != pnSizes[pnType] {
		return nil, fmt.Errorf("%d octets are not a %s", len(b), pnType)
	}
	var v any
	switch pnType {
	case "Boolean", "Unsigned8":
		v = uint64(b[0])
	case "Integer8":
		v = int64(int8(b[0]))
	case "Unsigned16":
		v = uint64(binary.BigEndian.Uint16(b))
	case "Integer16":
		v = int64(int16(binary.BigEndian.Uint16(b)))
	case "Unsigned32":
		v = uint64(binary.BigEndian.Uint32(b))
	case "Integer32":
		v = int64(int32(binary.BigEndian.Uint32(b)))
	case "Unsigned64":
		v = binary.BigEndian.Uint64(b)
	case "Integer64":
		v = int64(binary.BigEndian.Uint64(b))
	case "Float32":
		v = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case "Float64":
		v = math.Float64frombits(binary.BigEndian.Uint64(b))
	}
	if dataType == "bool" {
		f, _, _, _ := number(v)
		return f != 0, nil
	}
	return v, nil
}
