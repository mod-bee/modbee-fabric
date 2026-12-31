// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
)

type kind uint8

const (
	kindData    kind = iota // a data identifier (22, 2E)
	kindLive                // live data by its number (01), or from the freeze frame (02)
	kindVehicle             // about the vehicle (09)
	kindFaults              // stored faults (19 02)
	kindStored              // the emissions diagnostics' faults (03, 07, 0A)
	kindClear
	kindRoutine
	kindControl
	kindMemory
	kindReset
	kindSession
)

// point is a value an address names.
type point struct {
	kind kind
	unit *ID // nil: the connection's
	num  uint32
	what string // faults' kind; a routine's or a control's part; what is cleared; how it is reset
	wire pb.WireType

	// Of a record's bytes: byte 0 is the whole of it; bits > 0 is that many from bit.
	byte, bit, bits int
	layout          can.Layout

	freeze bool
	index  int   // which of a live number's values
	live   *live // nil: its bytes

	ask   string // of faults: "" in words, "count", or "one"
	fault [3]byte
	exact bool
	count int
}

var (
	place       = `(?::(\d{1,4})(?:\.([1-8])/([1-8]))?)?`
	dataForm    = regexp.MustCompile(`(?i)^did:(?:0x)?([0-9a-f]{1,4})` + place + `$`)
	liveForm    = regexp.MustCompile(`(?i)^(pid|freeze):(?:0x)?([0-9a-f]{1,2})(?:/([1-9]))?` + place + `$`)
	vehicleForm = regexp.MustCompile(`(?i)^info:(?:0x)?([0-9a-f]{1,2})$`)
	faultForm   = regexp.MustCompile(`(?i)^(faults:(?:active|pending|confirmed)|obd:(?:stored|pending|permanent))(?::([\w-]+))?$`)
	clearForm   = regexp.MustCompile(`(?i)^(faults|obd):clear$`)
	routineForm = regexp.MustCompile(`(?i)^routine:(?:0x)?([0-9a-f]{1,4})` + place + `$`)
	controlForm = regexp.MustCompile(`(?i)^control:(?:0x)?([0-9a-f]{1,4})(?::(release)|` + strings.TrimPrefix(place, "(?:") + `$`)
	memoryForm  = regexp.MustCompile(`(?i)^memory:(?:0x)?([0-9a-f]{1,8})$`)
	resetForm   = regexp.MustCompile(`(?i)^reset:(hard|key|soft)$`)
)

var resets = map[string]byte{"hard": 1, "key": 2, "soft": 3}

const addressHelp = "did:F190 for a data identifier, did:0200:3 from its byte 3, pid:0C for live data by its number, info:02 for the vehicle's number, " +
	"faults:confirmed or obd:stored for the faults, faults:clear, routine:0203, control:0200, memory:20001000, reset:soft or session"

func (p *point) place() string {
	s := ""
	if p.byte > 0 {
		s += fmt.Sprintf(":%d", p.byte)
	}
	if p.bits > 0 {
		s += fmt.Sprintf(".%d/%d", p.bit, p.bits)
	}
	return s
}

func (p *point) String() string {
	var s string
	switch p.kind {
	case kindData:
		s = fmt.Sprintf("did:%04X", p.num) + p.place()
	case kindLive:
		s = fmt.Sprintf("pid:%02X", p.num)
		if p.freeze {
			s = fmt.Sprintf("freeze:%02X", p.num)
		}
		if p.index > 1 {
			s += fmt.Sprintf("/%d", p.index)
		}
		s += p.place()
	case kindVehicle:
		s = fmt.Sprintf("info:%02X", p.num)
	case kindFaults, kindStored:
		s = map[kind]string{kindFaults: "faults:", kindStored: "obd:"}[p.kind] + p.what
		switch {
		case p.ask == "count":
			s += ":count"
		case p.ask == "one" && p.exact:
			s += ":" + codeExact(p.fault)
		case p.ask == "one":
			s += ":" + code(p.fault[:2])
		}
	case kindClear:
		s = p.what + ":clear"
	case kindRoutine:
		s = fmt.Sprintf("routine:%04X", p.num) + p.place()
	case kindControl:
		s = fmt.Sprintf("control:%04X", p.num) + p.place()
		if p.what == "release" {
			s += ":release"
		}
	case kindMemory:
		s = fmt.Sprintf("memory:%08X", p.num)
	case kindReset:
		s = "reset:" + p.what
	case kindSession:
		s = "session"
	}
	if p.unit != nil {
		s += "@" + p.unit.String()
	}
	return s
}

// codeExact writes a fault with its kind of failure, also when that is 0.
func codeExact(b [3]byte) string { return fmt.Sprintf("%s-%02X", code(b[:2]), b[2]) }

func hexNumber(s string) uint32 {
	n, _ := strconv.ParseUint(s, 16, 32)
	return uint32(n)
}

// parse reads an address, without its wire type.
func parse(address string) (*point, error) {
	a, at, has := strings.Cut(strings.TrimSpace(address), "@")
	p := &point{}
	if has {
		id, err := ParseID(at)
		if err != nil {
			return nil, err
		}
		p.unit = &id
	}
	a = strings.TrimSpace(a)
	in := func(byteAt, bit, bits string) error {
		if byteAt == "" {
			return nil
		}
		if p.byte, _ = strconv.Atoi(byteAt); p.byte < 1 || p.byte > maxMessage {
			return fmt.Errorf("a record's bytes are counted from 1 to %d, not %s", maxMessage, byteAt)
		}
		if bit != "" {
			p.bit, _ = strconv.Atoi(bit)
			p.bits, _ = strconv.Atoi(bits)
			if p.bit-1+p.bits > 8 {
				return fmt.Errorf("%s bits from bit %s reach past the byte", bits, bit)
			}
		}
		return nil
	}
	if m := dataForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num = kindData, hexNumber(m[1])
		return p, in(m[2], m[3], m[4])
	}
	if m := liveForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num, p.freeze, p.index = kindLive, hexNumber(m[2]), strings.EqualFold(m[1], "freeze"), 1
		if m[3] != "" {
			p.index, _ = strconv.Atoi(m[3])
		}
		if m[4] != "" {
			if m[3] != "" {
				return nil, fmt.Errorf("%s names one of its values, and a byte: it is one of them", a)
			}
			return p, in(m[4], m[5], m[6])
		}
		for _, v := range livesOf(byte(p.num)) {
			if v.index == p.index {
				p.live = v
			}
		}
		if p.live == nil && m[3] != "" {
			return nil, fmt.Errorf("live data %02X has no value %s", p.num, m[3])
		}
		return p, nil
	}
	if m := vehicleForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num = kindVehicle, hexNumber(m[1])
		return p, nil
	}
	if m := clearForm.FindStringSubmatch(a); m != nil {
		p.kind, p.what = kindClear, strings.ToLower(m[1])
		return p, nil
	}
	if m := faultForm.FindStringSubmatch(a); m != nil {
		group, what, _ := strings.Cut(strings.ToLower(m[1]), ":")
		p.kind, p.what = kindFaults, what
		if group == "obd" {
			p.kind = kindStored
		}
		switch {
		case m[2] == "":
		case strings.EqualFold(m[2], "count"):
			p.ask = "count"
		default:
			var err error
			if p.fault, p.exact, err = parseCode(m[2]); err != nil {
				return nil, err
			}
			if p.ask = "one"; p.exact && p.kind == kindStored {
				return nil, errors.New("these faults have no kind of failure behind their code: name it as P0301")
			}
		}
		return p, nil
	}
	if m := routineForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num = kindRoutine, hexNumber(m[1])
		return p, in(m[2], m[3], m[4])
	}
	if m := controlForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num, p.what = kindControl, hexNumber(m[1]), strings.ToLower(m[2])
		return p, in(m[3], m[4], m[5])
	}
	if m := memoryForm.FindStringSubmatch(a); m != nil {
		p.kind, p.num = kindMemory, hexNumber(m[1])
		return p, nil
	}
	if m := resetForm.FindStringSubmatch(a); m != nil {
		p.kind, p.what = kindReset, strings.ToLower(m[1])
		return p, nil
	}
	if strings.EqualFold(a, "session") {
		p.kind = kindSession
		return p, nil
	}
	return nil, fmt.Errorf("%q is not an address of a control unit's value: %s", address, addressHelp)
}

// pointOf reads an item's address with its wire type. big is the byte order of a value that names none.
func pointOf(it *pb.Item, big bool) (*point, error) {
	p, err := parse(it.GetAddress())
	if err != nil {
		return nil, err
	}
	p.wire, p.count = it.GetWireType(), drv.Count(it)
	isBool, isText, isBytes := p.wire == pb.WireType_BOOL, p.wire == pb.WireType_STRING, p.wire == pb.WireType_BYTES
	isNumber := drv.Size(p.wire) > 0 && p.wire != pb.WireType_DATETIME && !isBool
	not := func(as string) error {
		return fmt.Errorf("%s is read as %s, not as %s", p, as, strings.ToLower(p.wire.String()))
	}
	record := p.kind == kindData || p.kind == kindRoutine || p.kind == kindControl && p.what == "" || p.kind == kindLive && p.live == nil || p.kind == kindMemory
	if p.count > 1 && (!record || !isNumber || p.bits > 0) {
		return nil, fmt.Errorf("%s is one value: only numbers in a record are read several in a row", p)
	}
	switch {
	case record && p.bits > 0:
		if !isNumber && !isBool {
			return nil, not("a number, or true or false")
		}
	case record:
		p.layout = can.Layout{Offset: max(p.byte-1, 0), Count: p.count, Wire: p.wire, Big: it.GetByteOrder() == pb.ByteOrder_BIG || it.GetByteOrder() != pb.ByteOrder_LITTLE && big}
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
		if p.kind == kindMemory && (isText || isBytes) {
			return nil, not("a number, or true or false")
		}
	case p.kind == kindLive:
		if !isNumber && !isBool && !isText || isNumber && p.live.isText() && p.live.code {
			return nil, not("text")
		}
	case p.kind == kindVehicle:
		if !isText && !isBytes {
			return nil, not("text or bytes")
		}
	case p.kind == kindFaults, p.kind == kindStored:
		switch {
		case p.ask == "" && !isText:
			return nil, not("text")
		case p.ask == "count" && !isNumber:
			return nil, not("a number")
		case p.ask == "one" && !isBool:
			return nil, not("true or false")
		}
	case p.kind == kindSession:
		if !isNumber {
			return nil, not("a number")
		}
	default:
		if !isBool {
			return nil, not("true or false")
		}
	}
	return p, nil
}

// take is the point's value in a record.
func (p *point) take(data []byte) (any, error) {
	switch {
	case p.live != nil:
		return p.live.take(p.wire, data)
	case p.bits > 0:
		if p.byte > len(data) {
			return nil, fmt.Errorf("the record has %d bytes", len(data))
		}
		raw := uint64(data[p.byte-1] >> (p.bit - 1) & (1<<p.bits - 1))
		return can.Shape(p.wire, float64(raw), raw, nil)
	case p.wire == pb.WireType_STRING:
		if p.layout.Offset >= len(data) {
			return nil, fmt.Errorf("the record has %d bytes", len(data))
		}
		return textOf(data[p.layout.Offset:]), nil
	case p.whole():
		return p.wholeNumber(data)
	}
	return p.layout.Decode(data)
}

// whole says whether the point is a whole number that takes a record as long as it is.
func (p *point) whole() bool {
	switch p.wire {
	case pb.WireType_BOOL, pb.WireType_BYTES, pb.WireType_STRING, pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return false
	}
	return p.byte == 0 && p.count == 1 && p.kind != kindMemory
}

func (p *point) signed() bool {
	switch p.wire {
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		return true
	}
	return false
}

func (p *point) wholeNumber(data []byte) (any, error) {
	if len(data) == 0 || len(data) > 8 {
		return nil, fmt.Errorf("the record has %d bytes: name the byte a number is from, or read it as bytes or text", len(data))
	}
	var b [8]byte
	for i, x := range data {
		if p.layout.Big {
			b[8-len(data)+i] = x
		} else {
			b[7-i] = x
		}
	}
	raw := binary.BigEndian.Uint64(b[:])
	if p.signed() {
		n := int64(raw<<(64-8*len(data))) >> (64 - 8*len(data))
		if low, high := can.Limits(p.wire); float64(n) < low || float64(n) > high {
			return nil, fmt.Errorf("%d does not fit a %s", n, strings.ToLower(p.wire.String()))
		}
		return n, nil
	}
	if _, high := can.Limits(p.wire); p.wire != pb.WireType_UINT64 && float64(raw) > high {
		return nil, fmt.Errorf("%d does not fit a %s", raw, strings.ToLower(p.wire.String()))
	}
	return raw, nil
}

// lay is a record with the point's value over base, what it has now (nil: nobody knows).
func (p *point) lay(base []byte, v any) ([]byte, error) {
	switch {
	case p.bits > 0:
		f, err := can.Number(v, nil)
		if err != nil {
			return nil, err
		}
		if f < 0 || f != float64(uint64(f)) || f >= float64(uint64(1)<<p.bits) {
			return nil, fmt.Errorf("%v does not fit in %d bits", f, p.bits)
		}
		if p.byte > len(base) {
			return nil, fmt.Errorf("the record has %d bytes", len(base))
		}
		out := append([]byte(nil), base...)
		mask := byte(1<<p.bits-1) << (p.bit - 1)
		out[p.byte-1] = out[p.byte-1]&^mask | byte(f)<<(p.bit-1)
		return out, nil
	case p.wire == pb.WireType_STRING:
		text, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		at := p.layout.Offset
		if len(base) == 0 {
			if at > 0 {
				return nil, errors.New("the control unit does not say what is before it")
			}
			return []byte(text), nil
		}
		if at+len(text) > len(base) {
			return nil, fmt.Errorf("the text does not fit: there is room for %d characters", max(len(base)-at, 0))
		}
		out := append([]byte(nil), base...)
		fill := byte(' ')
		if base[len(base)-1] == 0 {
			fill = 0
		}
		for i := at; i < len(out); i++ {
			out[i] = fill
		}
		copy(out[at:], text)
		return out, nil
	case p.whole() && len(base) > 0 && len(base) <= 8:
		return p.layWhole(len(base), v)
	}
	if len(base) == 0 && p.layout.Offset > 0 {
		return nil, errors.New("the control unit does not say what is before it")
	}
	limit := maxMessage - 3
	if len(base) > 0 && p.wire != pb.WireType_BYTES {
		limit = len(base)
	}
	return p.layout.Encode(base, v, limit)
}

func (p *point) layWhole(n int, v any) ([]byte, error) {
	var raw uint64
	fits := false
	switch x := v.(type) {
	case uint64:
		raw, fits = x, n == 8 || x < 1<<(8*n)
		if p.signed() && fits {
			fits = x < 1<<(8*n-1)
		}
	case int64:
		raw = uint64(x)
		if p.signed() {
			fits = n == 8 || x >= -(1<<(8*n-1)) && x < 1<<(8*n-1)
		} else {
			fits = x >= 0 && (n == 8 || x < 1<<(8*n))
		}
	default:
		return nil, fmt.Errorf("%v is not a whole number", v)
	}
	if !fits {
		return nil, fmt.Errorf("%v does not fit in the record's %d bytes", v, n)
	}
	out := make([]byte, n)
	for i := range out {
		at := i
		if p.layout.Big {
			at = n - 1 - i
		}
		out[at] = byte(raw >> (8 * i))
	}
	return out, nil
}

// textOf is a record as text, without what fills it up.
func textOf(b []byte) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, string(b)))
}

func looksLikeText(b []byte) bool {
	n := 0
	for _, x := range b {
		switch {
		case x >= 0x20 && x < 0x7F:
			n++
		case x != 0 && x != 0xFF:
			return false
		}
	}
	return n >= 3
}
