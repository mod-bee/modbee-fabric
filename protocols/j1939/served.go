// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/otfabric/go-canbus/candb"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The groups of a device's faults: the active ones, those that were, and the requests to clear the ones and the others.
const (
	Faults         = pgnDM1
	PreviousFaults = pgnDM2
	ClearPrevious  = pgnDM3
	ClearActive    = pgnDM11
)

// Place is where a value lies that a device on the network sends or takes, at the driver's own addresses.
type Place struct{ p *point }

// Serve reads an address with its wire type ("uint16", "bool"…; a parameter's and a signal's come from what they are), a
// bool's bit and the byte order of a group's own bytes.
func Serve(address, wire string, bit int, little bool, db *candb.Database) (*Place, error) {
	p, err := parse(address)
	if err != nil {
		return nil, err
	}
	w := pb.WireType_FLOAT64
	switch p.kind {
	case kindParameter:
		w = p.param.wire()
	case kindSignal:
	case kindGroup:
		n, ok := pb.WireType_value[strings.ToUpper(strings.TrimSpace(wire))]
		if !ok {
			return nil, fmt.Errorf("%q is not a wire type", wire)
		}
		w = pb.WireType(n)
	default:
		return nil, fmt.Errorf("%s is a value of the network: a device sends and takes parameters, signals and the bytes of groups", p)
	}
	it := &pb.Item{Address: address, WireType: w, BitIndex: int32(bit)}
	if p, err = pointOf(it, little); err != nil {
		return nil, err
	}
	if err := p.find(db); err != nil {
		return nil, err
	}
	if p.kind == kindSignal {
		p.wire = signalWire(p.signal)
	}
	if network(p.pgn) || p.pgn == pgnDM1 {
		return nil, fmt.Errorf("group %d is the network's own", p.pgn)
	}
	return &Place{p}, nil
}

func (l *Place) String() string { return l.p.String() }

// PGN is the group the value is in.
func (l *Place) PGN() uint32 { return l.p.pgn }

// Device is the address in the place's own ("@0"); false without one.
func (l *Place) Device() (uint8, bool) { return uint8(max(l.p.at, 0)), l.p.at != anybody }

// Priority is the one its group is sent with.
func (l *Place) Priority() uint8 { return l.p.priority() }

// Cycle is how often the database has its message sent (0: it does not say).
func (l *Place) Cycle() time.Duration {
	if l.p.msg == nil {
		return 0
	}
	return time.Duration(l.p.msg.CycleTime) * time.Millisecond
}

// Take is the value in a message of its group.
func (l *Place) Take(data []byte) (any, error) { return l.p.take(data) }

// Lay is the group's message with the value over base (nil: a message without any value yet).
func (l *Place) Lay(base []byte, v any) ([]byte, error) {
	if q := l.p.param; q != nil && q.field > 0 {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		return q.layText(base, s)
	}
	return l.p.lay(base, v)
}

// None is the group's message with no value there: all ones, which is how a device says so.
func (l *Place) None(base []byte) []byte {
	p := l.p
	if p.param != nil && p.param.field > 0 {
		out, _ := p.param.layText(base, "")
		return out
	}
	ones := func(byte1, bit1, bits int) []byte {
		out := slices.Clone(base)
		for len(out) < max(8, byte1-1+(bit1-1+bits+7)/8) {
			out = append(out, 0xFF)
		}
		setBits(out, byte1, bit1, bits, 1<<bits-1)
		return out
	}
	switch {
	case p.kind == kindParameter:
		return ones(p.param.byte, p.param.bit, p.param.bits)
	case p.kind == kindSignal:
		out := slices.Clone(base)
		for len(out) < max(p.msg.Length, 1) {
			out = append(out, 0xFF)
		}
		_ = p.signal.Insert(out, 1<<p.signal.Length-1)
		return out
	case p.bits > 0:
		return ones(p.byte, p.bit, p.bits)
	case p.wire == pb.WireType_BOOL:
		return ones(max(p.byte, 1), p.layout.Bit+1, 1)
	case p.wire == pb.WireType_STRING || p.wire == pb.WireType_BYTES:
		out := slices.Clone(base[:min(len(base), p.layout.Offset)])
		for len(out) < 8 {
			out = append(out, 0xFF)
		}
		return out
	}
	out := base
	for i := range drv.Size(p.wire) {
		out = ones(p.layout.Offset+i+1, 1, 8)
		base = out
	}
	return out
}

// layText puts one of a group's texts in its place; each ends with a "*".
func (p *parameter) layText(base []byte, text string) ([]byte, error) {
	if strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > '~' || r == '*' }) {
		return nil, errors.New("such a text has plain letters, digits and signs, without a *")
	}
	n := 0
	for _, q := range parameters[p.pgn] {
		n = max(n, q.field)
	}
	if p.spn == 234 && len(base) > 0 {
		base = base[1:]
	}
	texts := strings.Split(string(base), "*")
	for len(texts) < n+1 {
		texts = append(texts, "")
	}
	texts[p.field-1] = text
	out := []byte(strings.Join(texts[:n], "*") + "*")
	if p.spn == 234 {
		out = append([]byte{1}, out...)
	}
	for len(out) < 8 {
		out = append(out, 0xFF)
	}
	if len(out) > maxMessage {
		return nil, fmt.Errorf("the text does not fit: a message has at most %d bytes", maxMessage)
	}
	return out, nil
}

// Lamps are the lamps a fault may light, by name, with their bits in a diagnostic message's first byte.
func Lamps() map[string]byte {
	out := map[string]byte{}
	for name, bit := range lamps {
		out[name] = 1 << (bit - 1)
	}
	return out
}
