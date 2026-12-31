// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Shape gives a number the form a wire type wants.
func Shape(w pb.WireType, v float64, raw uint64, texts []string) (any, error) {
	switch w {
	case pb.WireType_BOOL:
		return raw != 0, nil
	case pb.WireType_STRING:
		if raw < uint64(len(texts)) && texts[raw] != "" {
			return texts[raw], nil
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return v, nil
	}
	low, high := Limits(w)
	if v = math.Round(v); v < low || v > high {
		return nil, fmt.Errorf("%v does not fit a %s", v, strings.ToLower(w.String()))
	}
	if low < 0 {
		return int64(v), nil
	}
	return uint64(v), nil
}

// Limits are the numbers a wire type holds.
func Limits(w pb.WireType) (low, high float64) {
	switch w {
	case pb.WireType_INT8:
		return math.MinInt8, math.MaxInt8
	case pb.WireType_INT16:
		return math.MinInt16, math.MaxInt16
	case pb.WireType_INT32:
		return math.MinInt32, math.MaxInt32
	case pb.WireType_INT64:
		return math.MinInt64, 1<<63 - 1024
	case pb.WireType_UINT8:
		return 0, math.MaxUint8
	case pb.WireType_UINT16:
		return 0, math.MaxUint16
	case pb.WireType_UINT32:
		return 0, math.MaxUint32
	}
	return 0, 1<<64 - 2048
}

// Number reads a value somebody writes; a text may be one of texts.
func Number(v any, texts []string) (float64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case float32:
		return float64(x), nil
	case float64:
		return x, nil
	case string:
		for i, t := range texts {
			if t != "" && strings.EqualFold(t, strings.TrimSpace(x)) {
				return float64(i), nil
			}
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f, nil
		}
		return 0, fmt.Errorf("%q is not a number", x)
	}
	return 0, fmt.Errorf("%v is not a number", v)
}
