// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package drv is the driver framework every driver host is built on: a protocol is a
// dialer of connections that read and write items (the core's points: an id, an address, a wire type); the host
// (host.go) serves driver.proto over them — connections held open with reconnect, scan classes polled or natively
// subscribed, values sent on change. This file is the wire codec the register/byte protocols share.
package driver

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The platform's OPC qualities (shared-model / tag-pipeline).
const (
	QualityGood         = 192
	QualityLastKnown    = 257
	QualityBad          = 512
	QualityStale        = 516
	QualityNotConnected = 522
)

// Size is how many bytes one element of a wire type takes on a register/byte protocol (0 = variable / bits).
func Size(w pb.WireType) int {
	switch w {
	case pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8:
		return 1
	case pb.WireType_INT16, pb.WireType_UINT16:
		return 2
	case pb.WireType_INT32, pb.WireType_UINT32, pb.WireType_FLOAT32:
		return 4
	case pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT64, pb.WireType_DATETIME:
		return 8
	}
	return 0
}

// Count is an item's element count (0 means 1).
func Count(it *pb.Item) int {
	if it.GetCount() > 1 {
		return int(it.GetCount())
	}
	return 1
}

// Bad is a value with no data and the given quality.
func Bad(id uint32, quality uint32, tsMs int64) *pb.Value {
	return &pb.Value{ItemId: id, Quality: quality, SourceTsMs: tsMs}
}

// DecodeBE reads one element of wire type w from big-endian bytes. Strings are not handled here (each protocol has
// its own string layout).
func DecodeBE(w pb.WireType, b []byte) (any, error) {
	if n := Size(w); n > 0 && len(b) < n {
		return nil, fmt.Errorf("%s needs %d bytes, have %d", w, n, len(b))
	}
	switch w {
	case pb.WireType_BOOL:
		return b[0] != 0, nil
	case pb.WireType_INT8:
		return int64(int8(b[0])), nil
	case pb.WireType_UINT8:
		return uint64(b[0]), nil
	case pb.WireType_INT16:
		return int64(int16(binary.BigEndian.Uint16(b))), nil
	case pb.WireType_UINT16:
		return uint64(binary.BigEndian.Uint16(b)), nil
	case pb.WireType_INT32:
		return int64(int32(binary.BigEndian.Uint32(b))), nil
	case pb.WireType_UINT32:
		return uint64(binary.BigEndian.Uint32(b)), nil
	case pb.WireType_INT64:
		return int64(binary.BigEndian.Uint64(b)), nil
	case pb.WireType_UINT64:
		return binary.BigEndian.Uint64(b), nil
	case pb.WireType_FLOAT32:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), nil
	case pb.WireType_FLOAT64:
		return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
	case pb.WireType_BYTES:
		return append([]byte{}, b...), nil
	}
	return nil, fmt.Errorf("wire type %s is not a fixed-size number", w)
}

// EncodeBE writes one element of wire type w as big-endian bytes, from a value of any numeric kind.
func EncodeBE(w pb.WireType, v any) ([]byte, error) {
	f, i, u, isBool, err := numberOf(v)
	if err != nil {
		return nil, err
	}
	b := make([]byte, Size(w))
	switch w {
	case pb.WireType_BOOL:
		if isBool || f != 0 {
			b[0] = 1
		}
	case pb.WireType_INT8:
		if i < math.MinInt8 || i > math.MaxInt8 {
			return nil, rangeErr(v, w)
		}
		b[0] = byte(int8(i))
	case pb.WireType_UINT8:
		if f < 0 || u > math.MaxUint8 {
			return nil, rangeErr(v, w)
		}
		b[0] = byte(u)
	case pb.WireType_INT16:
		if i < math.MinInt16 || i > math.MaxInt16 {
			return nil, rangeErr(v, w)
		}
		binary.BigEndian.PutUint16(b, uint16(int16(i)))
	case pb.WireType_UINT16:
		if f < 0 || u > math.MaxUint16 {
			return nil, rangeErr(v, w)
		}
		binary.BigEndian.PutUint16(b, uint16(u))
	case pb.WireType_INT32:
		if i < math.MinInt32 || i > math.MaxInt32 {
			return nil, rangeErr(v, w)
		}
		binary.BigEndian.PutUint32(b, uint32(int32(i)))
	case pb.WireType_UINT32:
		if f < 0 || u > math.MaxUint32 {
			return nil, rangeErr(v, w)
		}
		binary.BigEndian.PutUint32(b, uint32(u))
	case pb.WireType_INT64:
		binary.BigEndian.PutUint64(b, uint64(i))
	case pb.WireType_UINT64:
		if f < 0 {
			return nil, rangeErr(v, w)
		}
		binary.BigEndian.PutUint64(b, u)
	case pb.WireType_FLOAT32:
		binary.BigEndian.PutUint32(b, math.Float32bits(float32(f)))
	case pb.WireType_FLOAT64:
		binary.BigEndian.PutUint64(b, math.Float64bits(f))
	default:
		return nil, fmt.Errorf("cannot write a %s here", w)
	}
	return b, nil
}

func rangeErr(v any, w pb.WireType) error {
	return fmt.Errorf("%v does not fit a %s", v, strings.ToLower(w.String()))
}

// numberOf reads a value the core sent as one of the numeric forms.
func numberOf(v any) (f float64, i int64, u uint64, isBool bool, err error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, 1, 1, true, nil
		}
		return 0, 0, 0, false, nil
	case int64:
		return float64(x), x, uint64(x), false, nil
	case uint64:
		return float64(x), int64(x), x, false, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, 0, 0, false, fmt.Errorf("%v is not a number a device can hold", x)
		}
		return x, int64(math.Round(x)), uint64(math.Max(0, math.Round(x))), false, nil
	}
	return 0, 0, 0, false, fmt.Errorf("%v (%T) is not a number", v, v)
}

// FromValue is the Go value a pb.Value carries (bool, int64, uint64, float64, string, []byte or a decoded JSON).
func FromValue(v *pb.Value) (any, error) {
	switch x := v.GetV().(type) {
	case *pb.Value_B:
		return x.B, nil
	case *pb.Value_I:
		return x.I, nil
	case *pb.Value_U:
		return x.U, nil
	case *pb.Value_D:
		return x.D, nil
	case *pb.Value_S:
		return x.S, nil
	case *pb.Value_Raw:
		return x.Raw, nil
	case *pb.Value_Json:
		var out any
		if err := json.Unmarshal([]byte(x.Json), &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	return nil, fmt.Errorf("no value")
}

// ToValue wraps a decoded element (or a slice of them, sent as JSON) as a good pb.Value.
func ToValue(id uint32, v any, tsMs int64) *pb.Value {
	out := &pb.Value{ItemId: id, Quality: QualityGood, SourceTsMs: tsMs}
	switch x := v.(type) {
	case bool:
		out.V = &pb.Value_B{B: x}
	case int64:
		out.V = &pb.Value_I{I: x}
	case uint64:
		out.V = &pb.Value_U{U: x}
	case float64:
		out.V = &pb.Value_D{D: x}
	case string:
		out.V = &pb.Value_S{S: x}
	case []byte:
		out.V = &pb.Value_Raw{Raw: x}
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return Bad(id, QualityBad, tsMs)
		}
		out.V = &pb.Value_Json{Json: string(raw)}
	}
	return out
}

// SameValue: unchanged value and quality (the host sends only changes). Values of one kind compare as they are; a
// structure or array whose JSON differs in its text is compared decoded.
func SameValue(a, b *pb.Value) bool {
	if a == nil || b == nil || a.GetQuality() != b.GetQuality() {
		return false
	}
	switch x := a.GetV().(type) {
	case *pb.Value_B:
		if y, ok := b.GetV().(*pb.Value_B); ok {
			return x.B == y.B
		}
	case *pb.Value_I:
		if y, ok := b.GetV().(*pb.Value_I); ok {
			return x.I == y.I
		}
	case *pb.Value_U:
		if y, ok := b.GetV().(*pb.Value_U); ok {
			return x.U == y.U
		}
	case *pb.Value_D:
		if y, ok := b.GetV().(*pb.Value_D); ok {
			return x.D == y.D
		}
	case *pb.Value_S:
		if y, ok := b.GetV().(*pb.Value_S); ok {
			return x.S == y.S
		}
	case *pb.Value_Raw:
		if y, ok := b.GetV().(*pb.Value_Raw); ok {
			return string(x.Raw) == string(y.Raw)
		}
	case *pb.Value_Json:
		if y, ok := b.GetV().(*pb.Value_Json); ok && x.Json == y.Json {
			return true
		}
	}
	return sameDecoded(a, b)
}

// sameDecoded compares two values as decoded (values of different kinds, structures written differently).
func sameDecoded(a, b *pb.Value) bool {
	av, aerr := FromValue(a)
	bv, berr := FromValue(b)
	if aerr != nil || berr != nil {
		return aerr != nil && berr != nil
	}
	if ab, ok := av.([]byte); ok {
		bb, ok := bv.([]byte)
		return ok && string(ab) == string(bb)
	}
	if _, ok := av.(map[string]any); ok {
		ja, _ := json.Marshal(av)
		jb, _ := json.Marshal(bv)
		return string(ja) == string(jb)
	}
	if _, ok := av.([]any); ok {
		ja, _ := json.Marshal(av)
		jb, _ := json.Marshal(bv)
		return string(ja) == string(jb)
	}
	return av == bv
}
