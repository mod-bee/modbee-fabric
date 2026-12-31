// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/otfabric/go-canbus/candb"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

type kind uint8

const (
	kindParameter kind = iota
	kindSignal
	kindGroup
	kindFaults
	kindClear
	kindName
	kindDevices
	kindBus
)

// anybody is the address of a point that takes its value from whoever sent it last.
const anybody = -1

// The groups the faults are in, and the ones that are asked for to clear them.
const (
	pgnDM1  = 65226
	pgnDM2  = 65227
	pgnDM3  = 65228
	pgnDM11 = 65235
)

// maxMessage is the longest message a point reaches into.
const maxMessage = 1785

// point is a value an address names.
type point struct {
	kind kind
	pgn  uint32
	at   int // the device's address, or anybody
	wire pb.WireType

	param  *parameter
	msg    *candb.Message // a signal's message, once the database is known
	signal *candb.Signal

	message, name string // Message.Signal

	// Of a group's own bytes: byte 0 is the whole of it; bits > 0 is that many from bit.
	byte, bit, bits int
	layout          can.Layout

	// what is asked of a fault message ("" the faults in words, count, a lamp, spn), or of the bus.
	what string
	spn  uint32
}

var (
	spnForm    = regexp.MustCompile(`(?i)^spn:(\d{1,6})$`)
	groupForm  = regexp.MustCompile(`(?i)^pgn:(0x[0-9a-f]{1,5}|\d{1,6})(?::(\d{1,4})(?:\.([1-8])/(\d{1,2}))?)?$`)
	faultForm  = regexp.MustCompile(`(?i)^dm([12])(?::(count|protect|warning|stop|malfunction|spn:(\d{1,6})))?$`)
	clearForm  = regexp.MustCompile(`(?i)^clear:(active|previous)$`)
	signalForm = regexp.MustCompile(`^([A-Za-z_]\w*)\.([A-Za-z_]\w*)$`)
	busForm    = regexp.MustCompile(`^bus:(` + strings.Join(busValues, "|") + `)$`)
)

var busValues = []string{"state", "address", "txErrors", "rxErrors", "txFrames", "rxFrames", "errorFrames", "dropped"}

const addressHelp = "spn:190@0 for a parameter of the device at address 0, Message.Signal@0 for one of the database, pgn:61444:4@0 for the bytes of a group " +
	"from byte 4, dm1@0 for the active faults, name@0, devices, or bus:state"

func (p *point) String() string {
	var s string
	switch p.kind {
	case kindParameter:
		s = fmt.Sprintf("spn:%d", p.param.spn)
	case kindSignal:
		s = p.message + "." + p.name
	case kindGroup:
		s = fmt.Sprintf("pgn:%d", p.pgn)
		if p.byte > 0 {
			s += fmt.Sprintf(":%d", p.byte)
		}
		if p.bits > 0 {
			s += fmt.Sprintf(".%d/%d", p.bit, p.bits)
		}
	case kindFaults:
		s = "dm1"
		if p.pgn == pgnDM2 {
			s = "dm2"
		}
		switch p.what {
		case "":
		case "spn":
			s += fmt.Sprintf(":spn:%d", p.spn)
		default:
			s += ":" + p.what
		}
	case kindClear:
		s = "clear:" + p.what
	case kindName:
		s = "name"
	case kindDevices:
		return "devices"
	case kindBus:
		return "bus:" + p.what
	}
	if p.at != anybody {
		s += fmt.Sprintf("@%d", p.at)
	}
	return s
}

// parse reads an address, without its wire type and without a database.
func parse(address string) (*point, error) {
	a := strings.TrimSpace(address)
	p := &point{at: anybody}
	if strings.EqualFold(a, "devices") {
		p.kind = kindDevices
		return p, nil
	}
	if m := busForm.FindStringSubmatch(a); m != nil {
		p.kind, p.what = kindBus, m[1]
		return p, nil
	}
	a, at, has := strings.Cut(a, "@")
	if has {
		n, err := strconv.ParseUint(strings.TrimSpace(at), 0, 8)
		if err != nil || n >= j1939bus.Null {
			return nil, fmt.Errorf("a device's address on the network is 0 to 253, not %q", at)
		}
		p.at = int(n)
	}
	a = strings.TrimSpace(a)
	if m := spnForm.FindStringSubmatch(a); m != nil {
		n, _ := strconv.ParseUint(m[1], 10, 32)
		p.param = parameterOf[uint32(n)]
		if p.param == nil {
			return nil, fmt.Errorf("parameter %d is not one the gateway knows by its number: name its group and byte (pgn:61444:4), or its signal in a CAN database", n)
		}
		p.kind, p.pgn = kindParameter, p.param.pgn
		return p, nil
	}
	if m := groupForm.FindStringSubmatch(a); m != nil {
		n, _ := strconv.ParseUint(m[1], 0, 32)
		p.kind, p.pgn = kindGroup, uint32(n)
		if !j1939bus.ValidPGN(p.pgn) {
			return nil, fmt.Errorf("%s is not a parameter group's number", m[1])
		}
		if m[2] != "" {
			if p.byte, _ = strconv.Atoi(m[2]); p.byte < 1 || p.byte > maxMessage {
				return nil, fmt.Errorf("a group's bytes are counted from 1 to %d, not %s", maxMessage, m[2])
			}
		}
		if m[3] != "" {
			p.bit, _ = strconv.Atoi(m[3])
			if p.bits, _ = strconv.Atoi(m[4]); p.bits < 1 || p.bits > 64 {
				return nil, fmt.Errorf("a value has 1 to 64 bits, not %s", m[4])
			}
		}
		return p, nil
	}
	if m := faultForm.FindStringSubmatch(a); m != nil {
		p.kind, p.pgn, p.what = kindFaults, pgnDM1, strings.ToLower(m[2])
		if m[1] == "2" {
			p.pgn = pgnDM2
		}
		if m[3] != "" {
			n, _ := strconv.ParseUint(m[3], 10, 32)
			if n >= 1<<19 {
				return nil, fmt.Errorf("a parameter's number is 0 to %d, not %d", 1<<19-1, n)
			}
			p.what, p.spn = "spn", uint32(n)
		}
		return p, nil
	}
	if m := clearForm.FindStringSubmatch(a); m != nil {
		p.kind, p.what, p.pgn = kindClear, strings.ToLower(m[1]), pgnDM11
		if p.what == "previous" {
			p.pgn = pgnDM3
		}
		return p, nil
	}
	if strings.EqualFold(a, "name") {
		if p.kind = kindName; p.at == anybody {
			return nil, errors.New("name needs the device's address (name@0)")
		}
		return p, nil
	}
	if m := signalForm.FindStringSubmatch(a); m != nil {
		p.kind, p.message, p.name = kindSignal, m[1], m[2]
		return p, nil
	}
	return nil, fmt.Errorf("%q is not a J1939 point: %s", strings.TrimSpace(address), addressHelp)
}

// pointOf reads a tag's address with its wire type, bit, count and byte order (little: the connection's).
func pointOf(it *pb.Item, little bool) (*point, error) {
	p, err := parse(it.GetAddress())
	if err != nil {
		return nil, err
	}
	p.wire = it.GetWireType()
	n := drv.Count(it)
	if n > 1 && (p.kind != kindGroup || p.bits > 0) {
		return nil, fmt.Errorf("%s is one value, without a count", p)
	}
	not := func(as string) error {
		return fmt.Errorf("%s is read as %s, not as %s", p, as, strings.ToLower(p.wire.String()))
	}
	isNumber := drv.Size(p.wire) > 0 && p.wire != pb.WireType_DATETIME && p.wire != pb.WireType_BOOL
	isBool, isText, isBytes := p.wire == pb.WireType_BOOL, p.wire == pb.WireType_STRING, p.wire == pb.WireType_BYTES
	switch p.kind {
	case kindParameter:
		if p.param.field > 0 && !isText {
			return nil, not("text")
		}
		if !isNumber && !isBool && !isText {
			return nil, not("a number, true or false, or text")
		}
	case kindSignal:
		if !isNumber && !isBool && !isText {
			return nil, not("a number, true or false, or text")
		}
	case kindGroup:
		if p.bits > 0 {
			if !isNumber && !isBool {
				return nil, not("a number, or true or false")
			}
			return p, nil
		}
		p.layout = can.Layout{Offset: max(p.byte-1, 0), Count: n, Wire: p.wire, Big: it.GetByteOrder() == pb.ByteOrder_BIG || it.GetByteOrder() != pb.ByteOrder_LITTLE && !little}
		if isBool {
			if b := it.GetBitIndex(); b > 7 {
				return nil, fmt.Errorf("a bool is one of a byte's bits, 0 to 7 (not %d)", b)
			} else if b > 0 {
				p.layout.Bit = int(b)
			}
		}
		if !isNumber && !isBool && !isText && !isBytes {
			return nil, not("a number, true or false, text or bytes")
		}
		if n > 1 && !isNumber {
			return nil, errors.New("only numbers are read several in a row")
		}
		if end := p.layout.Offset + drv.Size(p.wire)*n; end > maxMessage {
			return nil, fmt.Errorf("%s reaches to byte %d: a message has at most %d", p, end, maxMessage)
		}
	case kindFaults:
		switch {
		case p.what == "" && !isText && !isBytes:
			return nil, not("text or bytes")
		case p.what == "count" && !isNumber:
			return nil, not("a number")
		case p.what != "" && p.what != "count" && !isBool:
			return nil, not("true or false")
		}
	case kindClear:
		if !isBool {
			return nil, not("true or false")
		}
	case kindName, kindDevices:
		if !isText {
			return nil, not("text")
		}
	case kindBus:
		if p.what == "state" && !isText {
			return nil, not("text")
		}
		if p.what != "state" && !isNumber {
			return nil, not("a number")
		}
	}
	return p, nil
}

// find looks a signal's message up in the connection's database.
func (p *point) find(db *candb.Database) error {
	if p.kind != kindSignal {
		return nil
	}
	if db == nil {
		return fmt.Errorf("%s names a signal, and the connection has no CAN database", p)
	}
	if p.msg = db.MessageByName(p.message); p.msg == nil {
		return fmt.Errorf("the CAN database has no message %s", p.message)
	}
	if !p.msg.Extended {
		return fmt.Errorf("the CAN database's message %s has a short identifier: a J1939 message has 29 bits", p.message)
	}
	if p.signal = p.msg.Signal(p.name); p.signal == nil {
		return fmt.Errorf("the CAN database's message %s has no signal %s", p.message, p.name)
	}
	p.pgn, _ = j1939bus.SplitID(uint32(p.msg.ID))
	return nil
}

// take is the point's value in a message of its group.
func (p *point) take(data []byte) (any, error) {
	switch p.kind {
	case kindParameter:
		return p.param.take(p.wire, data)
	case kindSignal:
		return p.signalValue(data)
	case kindFaults:
		return p.faultValue(data)
	}
	switch {
	case p.bits > 0:
		raw, err := bitsAt(data, p.byte, p.bit, p.bits)
		if err == nil && p.wire == pb.WireType_BOOL && p.bits > 1 {
			err = said(raw, p.bits)
		}
		if err != nil {
			return nil, err
		}
		return can.Shape(p.wire, float64(raw), raw, nil)
	case p.wire == pb.WireType_STRING:
		if p.layout.Offset >= len(data) {
			return nil, fmt.Errorf("the message carries %d bytes", len(data))
		}
		text, _, _ := strings.Cut(clean(data[p.layout.Offset:]), "*")
		return strings.TrimSpace(text), nil
	}
	return p.layout.Decode(data)
}

// signalValue is a database signal's value. Where the database gives the signal a range, a value outside it that the
// standard keeps for "no value" or "in error" is that; without a range, or read as true or false, all such values are.
func (p *point) signalValue(data []byte) (any, error) {
	s := p.signal
	if !can.Active(p.msg, s, data) {
		return nil, fmt.Errorf("the message does not carry %s now", p.name)
	}
	if s.ValueType == candb.Integer && !s.Signed && slices.Contains([]int{2, 4, 8, 16, 24, 32}, s.Length) {
		raw, err := s.Extract(data)
		if err != nil {
			return nil, err
		}
		inRange := p.wire != pb.WireType_BOOL && s.Maximum > s.Minimum && float64(raw)*s.Factor+s.Offset <= s.Maximum
		described := p.wire == pb.WireType_STRING && slices.ContainsFunc(s.Values, func(d candb.ValueDescription) bool { return d.Value == int64(raw) })
		if err := said(raw, s.Length); err != nil && !inRange && !described {
			return nil, err
		}
	}
	return can.SignalValue(s, p.wire, data)
}

func (p *point) faultValue(data []byte) (any, error) {
	if p.wire == pb.WireType_BYTES {
		return slices.Clone(data), nil
	}
	if bit := lamps[p.what]; bit > 0 {
		raw, err := bitsAt(data, 1, bit, 2)
		if err == nil {
			err = said(raw, 2)
		}
		return raw == 1, err
	}
	faults, err := ReadFaults(data)
	if err != nil {
		return nil, err
	}
	switch p.what {
	case "count":
		return uint64(len(faults)), nil
	case "spn":
		return slices.ContainsFunc(faults, func(f Fault) bool { return f.SPN == p.spn }), nil
	}
	words := make([]string, len(faults))
	for i, f := range faults {
		words[i] = f.String()
	}
	return strings.Join(words, "; "), nil
}

// network says whether a group is the network's own, which nobody writes.
func network(pgn uint32) bool {
	return slices.Contains([]uint32{j1939bus.PGNETPData, j1939bus.PGNETPControl, j1939bus.PGNAck, j1939bus.PGNRequest, j1939bus.PGNTPData, j1939bus.PGNTPControl,
		j1939bus.PGNAddressClaim, j1939bus.PGNCommanded}, pgn)
}

// lay is a message with the point's value over base; what nobody gave a value says that there is none (0xFF).
func (p *point) lay(base []byte, v any) ([]byte, error) {
	if network(p.pgn) {
		return nil, fmt.Errorf("group %d is the network's own: it is not written", p.pgn)
	}
	n := 8
	switch p.kind {
	case kindParameter:
		n = length(p.pgn)
	case kindSignal:
		n = max(p.msg.Length, 1)
	case kindGroup:
		n = max(n, p.layout.Offset+drv.Size(p.wire)*max(p.layout.Count, 1))
		if p.bits > 0 {
			n = max(n, p.byte-1+(p.bit-1+p.bits+7)/8)
		}
		if p.byte == 0 && p.wire == pb.WireType_BYTES {
			return p.layout.Encode(nil, v, maxMessage)
		}
	default:
		return nil, fmt.Errorf("%s is read, not written", p)
	}
	out := slices.Clone(base)
	for len(out) < n {
		out = append(out, 0xFF)
	}
	switch {
	case p.kind == kindParameter:
		return out, p.param.lay(out, v)
	case p.kind == kindSignal:
		return can.LaySignal(p.msg, p.signal, out, v)
	case p.bits > 0:
		f, err := can.Number(v, nil)
		if err != nil {
			return nil, err
		}
		if f < 0 || f != float64(uint64(f)) || p.bits < 64 && f >= float64(uint64(1)<<p.bits) {
			return nil, fmt.Errorf("%v does not fit in %d bits", f, p.bits)
		}
		setBits(out, p.byte, p.bit, p.bits, uint64(f))
		return out, nil
	case p.wire == pb.WireType_STRING:
		text, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		out = append(out[:p.layout.Offset], text...)
		for len(out) < 8 {
			out = append(out, 0xFF)
		}
		if len(out) > maxMessage {
			return nil, fmt.Errorf("the text does not fit: a message has at most %d bytes", maxMessage)
		}
		return out, nil
	}
	return p.layout.Encode(out, v, maxMessage)
}

// priority is the one the database gives the message, or else what the standard gives the group.
func (p *point) priority() uint8 {
	if p.msg != nil {
		return uint8(uint32(p.msg.ID) >> 26 & 7)
	}
	if p.pgn == 0 || p.pgn == 1024 || p.pgn == 61444 || p.pgn == 61443 {
		return 3 // control, and what control goes by
	}
	return 6
}

// messageOf is the database's message of a group, the first when there are several.
func messageOf(db *candb.Database, pgn uint32) *candb.Message {
	if db == nil {
		return nil
	}
	for _, m := range db.Messages {
		if g, _ := j1939bus.SplitID(uint32(m.ID)); m.Extended && g == pgn {
			return m
		}
	}
	return nil
}
