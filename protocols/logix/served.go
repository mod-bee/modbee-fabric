// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"fmt"
	"strings"

	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// What the gateway's EtherNet/IP server (internal/ethernetipserver) holds is laid out as this driver reads and writes
// the same thing: a Logix tag as its CIP type, and a point of an assembly as little-endian octets at its offset.

// ServedWire is a wire type by its name ("int16", "float32", "bool", "string"…), or why it is not one.
func ServedWire(name string) (pb.WireType, error) {
	w, ok := pb.WireType_value[strings.ToUpper(strings.TrimSpace(name))]
	if !ok || pb.WireType(w) == pb.WireType_WIRE_UNSPECIFIED {
		return 0, fmt.Errorf("%q is not a wire type", name)
	}
	return pb.WireType(w), nil
}

// TagType is the CIP type a Logix tag of wire type w is (STRING: the STRING structure), or false when w has none.
func TagType(w pb.WireType) (cip.DataType, bool) {
	t, ok := cipType[w]
	return t, ok && t != 0
}

// TagValue is a value as a Logix tag of wire type w holds it, as this driver writes it, or why it does not fit.
func TagValue(w pb.WireType, v any) (ablogix.Value, error) { return typed(w, v) }

// FromTag is a Logix tag's value as this driver reads it as wire type w.
func FromTag(v ablogix.Value, w pb.WireType) (any, error) { return one(v, 0, w) }

// ImageSize is the octets a point of wire type w takes in an assembly (0: it has no fixed size there).
func ImageSize(w pb.WireType) int {
	if w == pb.WireType_DATETIME || w == pb.WireType_BYTES {
		return 0
	}
	return drv.Size(w)
}

// EncodeImage is a value as the octets of an assembly hold it (little-endian), as this driver writes an image.
func EncodeImage(w pb.WireType, v any) ([]byte, error) { return encodeLE(w, v) }

// DecodeImage is a value from the octets of an assembly, as this driver reads an image.
func DecodeImage(w pb.WireType, b []byte) (any, error) { return decodeLE(w, b) }
