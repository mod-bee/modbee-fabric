// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Place is where a value lies that a control unit has, at the driver's own addresses.
type Place struct{ p *point }

// Record names what a place is part of: the service it is read with, and its number.
type Record struct {
	Service byte
	Number  uint16
}

func (r Record) String() string {
	if r.Service == SvcRead {
		return fmt.Sprintf("data identifier %04X", r.Number)
	}
	return fmt.Sprintf("live data %02X", r.Number)
}

// Serve reads the address of a value a control unit has: a data identifier (did:0200, did:0200:3), or live data
// (pid:0C), with its wire type (live data's comes from what it is), a bool's bit and its byte order.
func Serve(address, wire string, bit int, big bool) (*Place, error) {
	p, err := parse(address)
	if err != nil {
		return nil, err
	}
	if p.unit != nil {
		return nil, fmt.Errorf("%s: a control unit has its own values, without another's identifier", p)
	}
	w := pb.WireType_FLOAT64
	switch {
	case p.kind == kindLive && p.live != nil && !p.freeze:
		w = p.live.wire()
	case p.kind == kindData:
		n, ok := pb.WireType_value[strings.ToUpper(strings.TrimSpace(wire))]
		if !ok {
			return nil, fmt.Errorf("%q is not a wire type", wire)
		}
		w = pb.WireType(n)
	case p.kind == kindLive:
		return nil, fmt.Errorf("%s: live data has the numbers and forms every vehicle has, and the gateway does not know this one; use a data identifier", p)
	default:
		return nil, fmt.Errorf("%s is something to ask of a control unit: one has data identifiers and live data", p)
	}
	if p, err = pointOf(&pb.Item{Address: address, WireType: w, BitIndex: int32(bit)}, big); err != nil {
		return nil, err
	}
	if p.kind == kindData && p.num == 0xF186 {
		return nil, errors.New("data identifier F186 is the diagnostic session: the control unit has it itself")
	}
	if p.whole() {
		p.byte = 1 // the record is this control unit's own: a number has the size of its type, and others may follow it
	}
	return &Place{p}, nil
}

func (l *Place) String() string { return l.p.String() }

// Record is what the value is part of.
func (l *Place) Record() Record {
	if l.p.kind == kindLive {
		return Record{SvcLive, uint16(l.p.num)}
	}
	return Record{SvcRead, uint16(l.p.num)}
}

// Text: the value is as long as it is, and nothing can lie behind it.
func (l *Place) Text() bool {
	return l.p.live == nil && l.p.bits == 0 && (l.p.wire == pb.WireType_STRING || l.p.wire == pb.WireType_BYTES)
}

// Start is the value's first byte, from 0; End the one after its last (a text's: its first).
func (l *Place) Start() int {
	switch {
	case l.p.live != nil:
		return l.p.live.at
	case l.p.bits > 0:
		return l.p.byte - 1
	}
	return l.p.layout.Offset
}

func (l *Place) End() int {
	switch {
	case l.p.live != nil:
		return liveLength(byte(l.p.num))
	case l.p.bits > 0:
		return l.p.byte
	case l.Text():
		return l.p.layout.Offset
	}
	return l.p.layout.Offset + max(drv.Size(l.p.wire), 1)*max(l.p.layout.Count, 1)
}

// liveLength is how long the answer with live data is: the same in every vehicle.
func liveLength(pid byte) int {
	n := map[byte]int{1: 4, 3: 2, 0x66: 5, 0x67: 3}[pid]
	for _, v := range livesOf(pid) {
		n = max(n, v.at+v.size)
	}
	return n
}

// Take is the value in a record.
func (l *Place) Take(record []byte) (any, error) { return l.p.take(record) }

// Lay puts the value into a record that is long enough for it, or, a text, makes it that long.
func (l *Place) Lay(record []byte, v any) ([]byte, error) {
	switch {
	case l.p.live != nil:
		return l.p.live.lay(record, v)
	case l.Text():
		at := l.p.layout.Offset
		var b []byte
		switch x := v.(type) {
		case string:
			b = []byte(x)
		case []byte:
			b = x
		default:
			return nil, fmt.Errorf("%v is not text", v)
		}
		if at+len(b) > maxMessage-3 {
			return nil, fmt.Errorf("a record has at most %d bytes", maxMessage-3)
		}
		return append(slices.Clone(record[:at]), b...), nil
	case l.p.bits > 0:
		return l.p.lay(record, v)
	}
	return l.p.layout.Encode(record, v, len(record))
}

// ParseFault reads a fault's code: P0301, P0301-11, or six digits.
func ParseFault(s string) ([3]byte, error) {
	b, _, err := parseCode(s)
	return b, err
}

// Lamp is live data 01: the malfunction lamp and how many faults are stored.
func Lamp(on bool, faults int) []byte {
	b := byte(min(faults, 0x7F))
	if on {
		b |= 0x80
	}
	return []byte{b, 0, 0, 0}
}

// Numbers is the answer to which of the 32 numbers after from there are.
func Numbers(from byte, has func(n byte) bool) []byte {
	var bits uint32
	for i := 1; i <= 0x20 && int(from)+i < 0x100; i++ {
		if has(from + byte(i)) {
			bits |= 1 << (32 - i)
		}
	}
	for n := int(from) + 0x21; n < 0x100; n++ {
		if has(byte(n)) {
			bits |= 1
		}
	}
	return binary.BigEndian.AppendUint32(nil, bits)
}
