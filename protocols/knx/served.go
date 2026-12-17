// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"fmt"
	"strings"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/dpt"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Served is one group value as this driver reads and writes it at the same address: how the gateway's KNX server
// (internal/knxserver) holds a tag as a group object. The same datapoint types, spellings and conversions both ways.
type Served struct {
	p    point
	wire pb.WireType
}

// tagWire is the wire type a gateway tag of a data type reads a group value as.
var tagWire = map[string]pb.WireType{
	"bool": pb.WireType_BOOL, "int": pb.WireType_INT64, "float": pb.WireType_FLOAT64, "string": pb.WireType_STRING,
	"json": pb.WireType_JSON,
}

// Serve reads a group address with its datapoint type (1/2/3:DPT_Value_Temp, 1/515:DPT_Switch) for a tag of a data
// type (bool, int, float, string, json), or why the type does not carry it.
func Serve(address, dataType string) (*Served, error) {
	w, ok := tagWire[dataType]
	if !ok {
		return nil, fmt.Errorf("a %s tag has no KNX form", dataType)
	}
	p, err := pointOf(&pb.Item{Address: address, WireType: w})
	if err != nil {
		return nil, err
	}
	if p.m != nil {
		return nil, fmt.Errorf("%s is a device's or the interface's own point: a server serves group addresses", strings.TrimSpace(address))
	}
	return &Served{p: p, wire: w}, nil
}

// Group is the group address.
func (s *Served) Group() knx.GroupAddress { return s.p.ga }

// Type is the datapoint type.
func (s *Served) Type() *dpt.Type { return s.p.t }

// Encode is a tag's value as the group object's bytes, or why it does not fit the datapoint type (its range included).
func (s *Served) Encode(v any) ([]byte, error) {
	gv, err := encode(s.p, v)
	if err != nil {
		return nil, err
	}
	return gv.Data, nil
}

// Numeric is whether the datapoint type's value is a number: a count, signed or not, or a value with fractions or a
// scale (DPT 5, 6, 7, 8, 9, 12, 13, 14, 17, 29), as the driver reads it (values.go kindOf). Not on/off, text, an
// enumeration, a set of flags, a date or time, or a structure.
func (s *Served) Numeric() bool {
	return s.p.kind == kindUint || s.p.kind == kindInt || s.p.kind == kindFloat
}

// Number is a group object's bytes as a number in the datapoint type's own unit (21.5 for 21.5 °C, 50 for 50 %);
// false when the type is not a number or the bytes are not one of its values.
func (s *Served) Number(raw []byte) (float64, bool) {
	if !s.Numeric() {
		return 0, false
	}
	v, err := s.p.t.Decode(raw)
	if err != nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case uint64:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint8:
		return float64(x), true
	}
	return 0, false
}

// Decode is a group object's bytes as the tag's value.
func (s *Served) Decode(raw []byte) (any, error) { return valueOf(s.p, raw, s.wire) }

// InterfaceName is a network interface's name, given as its name or as one of its IP addresses ("": none).
func InterfaceName(s string) (string, error) {
	name, _, err := interfaceOf(s)
	return name, err
}
