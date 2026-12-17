// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"strings"
	"time"

	"github.com/otfabric/go-modbus/codec"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A point's ENCODING is one of go-modbus's register codecs, named in its options (`{"codec": "int32_m10k/order:
// low_to_high"}`): the values a wire type with byte and word order does not describe — 48-bit and sign-magnitude
// integers, Schneider's modulo-10000 numbers, BCD, fixed and reversed ASCII and UTF-16 text, date-times (S2000,
// IEC 60870 CP56Time2a, Y-M-D-h-m-s), MAC and IP addresses. The codec's layout is its own; the point's wire type is
// the kind of value it gives.

type pointOptions struct {
	Codec string `json:"codec"`
}

// kindWire: the wire type a codec's values are read as.
var kindWire = map[codec.CodecValueKind]pb.WireType{
	codec.CodecValueUint16: pb.WireType_UINT16, codec.CodecValueInt16: pb.WireType_INT16,
	codec.CodecValueUint32: pb.WireType_UINT32, codec.CodecValueInt32: pb.WireType_INT32,
	codec.CodecValueUint48: pb.WireType_UINT64, codec.CodecValueInt48: pb.WireType_INT64,
	codec.CodecValueUint64: pb.WireType_UINT64, codec.CodecValueInt64: pb.WireType_INT64,
	codec.CodecValueFloat32: pb.WireType_FLOAT32, codec.CodecValueFloat64: pb.WireType_FLOAT64,
	codec.CodecValueString: pb.WireType_STRING, codec.CodecValueIP: pb.WireType_STRING, codec.CodecValueHardwareAddr: pb.WireType_STRING,
	codec.CodecValueByteSlice: pb.WireType_BYTES, codec.CodecValueUint8Slice: pb.WireType_BYTES,
	codec.CodecValueTime: pb.WireType_DATETIME,
}

// pointCodec is the item's codec, nil when it names none.
func pointCodec(it *pb.Item) (codec.RuntimeCodec, codec.CodecValueKind, error) {
	raw := strings.TrimSpace(it.GetOptionsJson())
	if raw == "" || raw == "{}" {
		return nil, 0, nil
	}
	var o pointOptions
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return nil, 0, fmt.Errorf("the point's options: %w", err)
	}
	if o.Codec == "" {
		return nil, 0, nil
	}
	d, ok := codec.CodecDescriptorByID(o.Codec)
	if !ok {
		return nil, 0, fmt.Errorf("%q is not a go-modbus codec (e.g. int32_m10k/order:low_to_high, bcd/registers:2, datetime_iec870_utc, ip_addr, eui48)", o.Codec)
	}
	c, err := codec.RuntimeCodecFromDescriptor(d)
	if err != nil {
		return nil, 0, err
	}
	if want := kindWire[d.ValueKind]; want != it.GetWireType() {
		return nil, 0, fmt.Errorf("the codec %s gives %s values: read the point as %s", o.Codec, d.ValueKind, strings.ToLower(want.String()))
	}
	return c, d.ValueKind, nil
}

// codecWidth: the registers one element of a codec point takes.
func codecWidth(c codec.RuntimeCodec) int { return int(c.RegisterSpec().Count) }

// fromCodec turns a codec's value into the driver's (numbers as int64, uint64 or float64; addresses and times as
// text).
func fromCodec(v any) any {
	switch x := v.(type) {
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case float32:
		return float64(x)
	case net.IP:
		return x.String()
	case net.HardwareAddr:
		return x.String()
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	}
	return v
}

// toCodec turns a written value into the codec's own kind.
func toCodec(v any, k codec.CodecValueKind) (any, error) {
	num := func() (float64, error) {
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		case uint64:
			return float64(x), nil
		}
		return 0, fmt.Errorf("a number")
	}
	whole := func(lo, hi float64) (float64, error) {
		f, err := num()
		if err != nil {
			return 0, err
		}
		if f != math.Trunc(f) || f < lo || f > hi {
			return 0, fmt.Errorf("a whole number from %.0f to %.0f", lo, hi)
		}
		return f, nil
	}
	text := func() (string, error) {
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("text")
		}
		return s, nil
	}
	switch k {
	case codec.CodecValueInt16:
		f, err := whole(math.MinInt16, math.MaxInt16)
		return int16(f), err
	case codec.CodecValueUint16:
		f, err := whole(0, math.MaxUint16)
		return uint16(f), err
	case codec.CodecValueInt32:
		f, err := whole(math.MinInt32, math.MaxInt32)
		return int32(f), err
	case codec.CodecValueUint32:
		f, err := whole(0, math.MaxUint32)
		return uint32(f), err
	case codec.CodecValueInt48, codec.CodecValueInt64:
		if i, ok := v.(int64); ok {
			return i, nil
		}
		f, err := whole(math.MinInt64, math.MaxInt64)
		return int64(f), err
	case codec.CodecValueUint48, codec.CodecValueUint64:
		if u, ok := v.(uint64); ok {
			return u, nil
		}
		if i, ok := v.(int64); ok && i >= 0 {
			return uint64(i), nil
		}
		f, err := whole(0, math.MaxUint64)
		return uint64(f), err
	case codec.CodecValueFloat32:
		f, err := num()
		return float32(f), err
	case codec.CodecValueFloat64:
		return num()
	case codec.CodecValueString:
		return text()
	case codec.CodecValueByteSlice, codec.CodecValueUint8Slice:
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("bytes")
		}
		return b, nil
	case codec.CodecValueIP:
		s, err := text()
		ip := net.ParseIP(s)
		if err != nil || ip == nil {
			return nil, fmt.Errorf("an IP address")
		}
		return ip, nil
	case codec.CodecValueHardwareAddr:
		s, err := text()
		if err != nil {
			return nil, err
		}
		return net.ParseMAC(s)
	case codec.CodecValueTime:
		switch x := v.(type) {
		case string:
			return time.Parse(time.RFC3339Nano, x)
		case int64:
			return time.UnixMilli(x).UTC(), nil
		case float64:
			return time.UnixMilli(int64(x)).UTC(), nil
		}
		return nil, fmt.Errorf("ISO text (2026-10-27T10:00:00Z) or milliseconds since 1970")
	}
	return nil, fmt.Errorf("no value of kind %s", k)
}

// decode reads an item's value from its registers: through its codec, or the register codec.
func (c *conn) decode(it *pb.Item, regs []uint16) (any, error) {
	cd, _, err := pointCodec(it)
	if err != nil {
		return nil, err
	}
	if cd == nil {
		return decodeRegs(it, regs, c.order)
	}
	w := codecWidth(cd)
	n := drv.Count(it)
	out := make([]any, n)
	for e := range out {
		v, err := codec.DecodeRegistersAny(regs[e*w:(e+1)*w], cd)
		if err != nil {
			return nil, err
		}
		out[e] = fromCodec(v)
	}
	if n == 1 {
		return out[0], nil
	}
	return out, nil
}

// encode is the registers that hold one value of the item.
func (c *conn) encode(it *pb.Item, v any) ([]uint16, error) {
	cd, kind, err := pointCodec(it)
	if err != nil {
		return nil, err
	}
	if cd == nil {
		return encodeRegs(it, v, c.order)
	}
	cv, err := toCodec(v, kind)
	if err != nil {
		return nil, fmt.Errorf("the codec takes %v", err)
	}
	return codec.EncodeRegistersAny(cv, cd)
}
