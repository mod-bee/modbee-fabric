// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"encoding/json"
	"fmt"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Served is one value held in S7 memory, laid out as this driver reads and writes it at the same address: how the
// gateway's S7 server (internal/s7server) holds a tag. One element; a bool is one bit.
type Served struct {
	addr Address
	it   *pb.Item
	f    format
}

// Serve lays out a value: its address (%DB1.DBW20, %DB1.DBX0.3, %MW10, %M0.1, %I0.0, %Q1.2, %T5, %C3, %VW10), its wire
// type ("int16", "float32", "bool", "string"…), its S7 type ("" or "auto" for the wire type's own reading: STRING,
// WSTRING, CHAR, WCHAR, S5TIME, TIME, LTIME, DATE, TIME_OF_DAY, LTIME_OF_DAY, DATE_AND_TIME, DTL, LDT) and a text value's
// declared length. A server holds no peripheral I/O and no CPU points.
func Serve(address, wire, s7Type string, length int) (*Served, error) {
	w, ok := pb.WireType_value[strings.ToUpper(strings.TrimSpace(wire))]
	if !ok || pb.WireType(w) == pb.WireType_WIRE_UNSPECIFIED {
		return nil, fmt.Errorf("%q is not a wire type", wire)
	}
	if length < 0 {
		return nil, fmt.Errorf("a length is not negative")
	}
	opts := ""
	if t := strings.TrimSpace(s7Type); t != "" {
		b, _ := json.Marshal(map[string]string{"s7Type": t})
		opts = string(b)
	}
	it := &pb.Item{Address: address, WireType: pb.WireType(w), BitIndex: -1, StringLength: uint32(length), OptionsJson: opts}
	a, f, err := validate(it)
	if err != nil {
		return nil, err
	}
	switch {
	case a.System != "":
		return nil, fmt.Errorf("%s is the CPU's own point: a server serves memory", a.System)
	case a.Area == "P":
		return nil, fmt.Errorf("%s: a server holds no peripheral I/O (use %%I or %%Q)", address)
	case f.k == kBytes:
		return nil, fmt.Errorf("a server serves values, not raw bytes")
	}
	return &Served{addr: a, it: it, f: f}, nil
}

// Area is the memory the value is in: "DB", "I", "Q", "M", "T" or "C".
func (s *Served) Area() string {
	if strings.HasPrefix(s.addr.Area, "DB") {
		return "DB"
	}
	return s.addr.Area
}

// DB is the data block's number (0 outside data blocks).
func (s *Served) DB() int {
	if s.Area() != "DB" {
		return 0
	}
	return area(s.addr.Area, 0, 0).DBNumber
}

// Start is the value's first byte (a timer's or counter's element n is at byte 2n).
func (s *Served) Start() int {
	if s.addr.elements() {
		return 2 * s.addr.Offset
	}
	return s.addr.Offset
}

// Size is the number of bytes the value takes (a bit: its byte).
func (s *Served) Size() int { return s.f.width }

// Bit is a bool's bit (0..7), or -1.
func (s *Served) Bit() int {
	if s.f.k != kBool {
		return -1
	}
	return s.addr.Bit
}

// Writable is whether a client may write the area at all: inputs, timers and counters it may not.
func (s *Served) Writable() bool { return s.addr.Area != "I" && !s.addr.elements() }

// String is the address, as this driver writes it.
func (s *Served) String() string { return s.addr.String() }

// Encode is a value's bytes (a bool: one byte, 0 or 1).
func (s *Served) Encode(v any) ([]byte, error) {
	if s.f.k == kBool {
		on, err := drv.Truthy(v)
		if err != nil {
			return nil, err
		}
		if on {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	}
	return encodeElem(s.f, s.it, v)
}

// Decode is the value in bytes Encode laid out (a bool: bit 0 of the one byte).
func (s *Served) Decode(b []byte) (any, error) {
	if len(b) != s.f.width {
		return nil, fmt.Errorf("%s takes %d bytes, not %d", s.addr, s.f.width, len(b))
	}
	return decodeElem(s.f, s.it.GetWireType(), b, 0)
}
