// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/otfabric/go-canbus/isotp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The address grammar, one alternative per kind of point (edge-contract FIELD_PROTOCOLS 'can' carries the same pattern):
//
//	0x123:2  0x18FEF100  0x00000123:4      a CAN or CAN FD frame and the byte a value starts at (0-63)
//	xl:0x123:100  xl:0x123@5:0             a CAN XL frame by priority (0-0x7FF), its VCID (0-255), the byte (0-2047)
//	isotp:0x7E0/0x7E8:2                    an ISO-TP message: sent on the first identifier, received on the second
//	isotp-ext:0x6F1.12/0x612.F1            extended addressing (target address byte after each identifier)
//	isotp-mix:0x18CEF1A0.33/0x18CEA0F1.33  mixed addressing (address extension byte after each identifier)
//	EngineData.EngineSpeed                 a signal of the connection's CAN database (message.signal)
//	bus:state  bus:txErrors                the bus itself: controller state, error counters, frame counters
const (
	frameID  = `0[xX](?:[0-9A-Fa-f]{1,7}|[01][0-9A-Fa-f]{7})`
	byte64   = `(?:[0-9]|[1-5][0-9]|6[0-3])`
	xlPrio   = `0[xX][0-7]?[0-9A-Fa-f]{1,2}`
	vcid     = `(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])`
	byte2048 = `(?:204[0-7]|20[0-3][0-9]|1[0-9]{3}|[1-9][0-9]{0,2}|0)`
	tpStd    = `0[xX][0-7]?[0-9A-Fa-f]{1,2}`
	tpExt    = `0[xX][01][0-9A-Fa-f]{7}`
	byte4095 = `(?:409[0-4]|40[0-8][0-9]|[1-3][0-9]{3}|[1-9][0-9]{0,2}|0)`
	hexByte  = `[0-9A-Fa-f]{2}`
	name     = `[A-Za-z_][A-Za-z0-9_]*`
)

// busValues are the bus's own points (bus:<name>).
var busValues = []string{"state", "txErrors", "rxErrors", "txFrames", "rxFrames", "errorFrames", "dropped"}

var (
	frameForm  = regexp.MustCompile(`^(` + frameID + `)(?::(` + byte64 + `))?$`)
	xlForm     = regexp.MustCompile(`^xl:(` + xlPrio + `)(?:@(` + vcid + `))?(?::(` + byte2048 + `))?$`)
	tpForm     = regexp.MustCompile(`^isotp:(?:(` + tpStd + `)/(` + tpStd + `)|(` + tpExt + `)/(` + tpExt + `))(?::(` + byte4095 + `))?$`)
	tpAddrForm = regexp.MustCompile(`^isotp-(ext|mix):(?:(` + tpStd + `)\.(` + hexByte + `)/(` + tpStd + `)\.(` + hexByte + `)|(` + tpExt + `)\.(` + hexByte + `)/(` + tpExt + `)\.(` + hexByte + `))(?::(` + byte4095 + `))?$`)
	signalForm = regexp.MustCompile(`^(` + name + `)\.(` + name + `)$`)
	busForm    = regexp.MustCompile(`^bus:(` + strings.Join(busValues, "|") + `)$`)
)

// The most a value's bytes may reach into what carries it.
const (
	maxFrame   = 64   // a CAN FD frame's payload (a classical frame's is 8)
	maxXL      = 2048 // a CAN XL frame's
	maxMessage = 4095 // an ISO-TP message's
)

// classicBytes is a classical CAN frame's payload.
const classicBytes = 8

type kind uint8

const (
	kindFrame kind = iota
	kindXL
	kindISOTP
	kindSignal
	kindBus
)

// key names the frames a point reads: an identifier (11- or 29-bit), or a CAN XL priority with its VCID.
type key struct {
	id   uint32
	ext  bool
	xl   bool
	vcid uint8
}

func (k key) String() string {
	switch {
	case k.xl && k.vcid > 0:
		return fmt.Sprintf("xl:0x%X@%d", k.id, k.vcid)
	case k.xl:
		return fmt.Sprintf("xl:0x%X", k.id)
	case k.ext && k.id <= 0x7FF:
		return fmt.Sprintf("0x%08X", k.id)
	}
	return fmt.Sprintf("0x%X", k.id)
}

// tpKey names an ISO-TP link: the identifiers it sends and receives on, and its addressing.
type tpKey struct {
	tx, rx         uint32
	ext            bool
	mode           isotp.Addressing
	txAddr, rxAddr byte
}

func (k tpKey) String() string {
	id := func(v uint32) string {
		if k.ext {
			return fmt.Sprintf("0x%08X", v)
		}
		return fmt.Sprintf("0x%X", v)
	}
	switch k.mode {
	case isotp.Extended:
		return fmt.Sprintf("isotp-ext:%s.%02X/%s.%02X", id(k.tx), k.txAddr, id(k.rx), k.rxAddr)
	case isotp.Mixed:
		return fmt.Sprintf("isotp-mix:%s.%02X/%s.%02X", id(k.tx), k.txAddr, id(k.rx), k.rxAddr)
	}
	return fmt.Sprintf("isotp:%s/%s", id(k.tx), id(k.rx))
}

// source is where a point's bytes come from: frames with a key, or the messages of an ISO-TP link.
type source struct {
	k    key
	tp   tpKey
	isTP bool
}

// point is where a point's value lies.
type point struct {
	kind kind
	src  source
	// offset is the byte the value starts at; whole: the address names no byte (0x123), so a bytes point is all of it.
	offset int
	whole  bool
	wire   pb.WireType
	count  int
	little bool
	bit    int
	// message and signal name a signal of the connection's database; status a value of the bus.
	message, signal string
	status          string
}

func hexID(s string) uint32 {
	v, _ := strconv.ParseUint(s[2:], 16, 32)
	return uint32(v)
}

// frameKey is the key of a frame identifier: extended above 0x7FF or written with all eight digits.
func frameKey(s string) key {
	id := hexID(s)
	return key{id: id, ext: id > 0x7FF || len(s) == 10}
}

func hexAddr(s string) byte {
	v, _ := strconv.ParseUint(s, 16, 8)
	return byte(v)
}

const addressHelp = "a frame's identifier in hex and the byte a value starts at (0x123:2, 0x18FEF100:0, 0x123 for the whole payload), " +
	"xl:0x123:0 for a CAN XL frame, isotp:0x7E0/0x7E8 for an ISO-TP message, Message.Signal from the CAN database, or bus:state"

// parse reads an address into a point with no wire type yet.
func parse(address string) (point, error) {
	a := strings.TrimSpace(address)
	var p point
	at := ""
	switch {
	case frameForm.MatchString(a):
		m := frameForm.FindStringSubmatch(a)
		p = point{kind: kindFrame, src: source{k: frameKey(m[1])}}
		at = m[2]
	case xlForm.MatchString(a):
		m := xlForm.FindStringSubmatch(a)
		k := key{id: hexID(m[1]), xl: true}
		if m[2] != "" {
			v, _ := strconv.Atoi(m[2])
			k.vcid = uint8(v)
		}
		p = point{kind: kindXL, src: source{k: k}}
		at = m[3]
	case tpForm.MatchString(a):
		m := tpForm.FindStringSubmatch(a)
		k := tpKey{mode: isotp.Normal}
		if m[1] != "" {
			k.tx, k.rx = hexID(m[1]), hexID(m[2])
		} else {
			k.tx, k.rx, k.ext = hexID(m[3]), hexID(m[4]), true
		}
		p = point{kind: kindISOTP, src: source{tp: k, isTP: true}}
		at = m[5]
	case tpAddrForm.MatchString(a):
		m := tpAddrForm.FindStringSubmatch(a)
		k := tpKey{mode: isotp.Extended}
		if m[1] == "mix" {
			k.mode = isotp.Mixed
		}
		if m[2] != "" {
			k.tx, k.txAddr, k.rx, k.rxAddr = hexID(m[2]), hexAddr(m[3]), hexID(m[4]), hexAddr(m[5])
		} else {
			k.tx, k.txAddr, k.rx, k.rxAddr, k.ext = hexID(m[6]), hexAddr(m[7]), hexID(m[8]), hexAddr(m[9]), true
		}
		p = point{kind: kindISOTP, src: source{tp: k, isTP: true}}
		at = m[10]
	case signalForm.MatchString(a):
		m := signalForm.FindStringSubmatch(a)
		return point{kind: kindSignal, message: m[1], signal: m[2]}, nil
	case busForm.MatchString(a):
		return point{kind: kindBus, status: busForm.FindStringSubmatch(a)[1]}, nil
	default:
		return point{}, fmt.Errorf("%q is not a CAN point: %s", address, addressHelp)
	}
	p.whole = at == ""
	if !p.whole {
		p.offset, _ = strconv.Atoi(at)
	}
	return p, nil
}

// reach is how far into its frame or message a point's bytes may go.
func (p point) reach() int {
	switch p.kind {
	case kindXL:
		return maxXL
	case kindISOTP:
		return maxMessage
	}
	return maxFrame
}

// tagOf reads a point's address with its wire type, count and byte order (littleByDefault: the connection's).
func tagOf(it *pb.Item, littleByDefault bool) (point, error) {
	p, err := parse(it.GetAddress())
	if err != nil {
		return point{}, err
	}
	p.wire, p.count, p.little = it.GetWireType(), drv.Count(it), littleByDefault
	switch it.GetByteOrder() {
	case pb.ByteOrder_BIG:
		p.little = false
	case pb.ByteOrder_LITTLE:
		p.little = true
	}
	switch p.kind {
	case kindSignal:
		return p, p.signalWire()
	case kindBus:
		return p, p.busWire()
	}
	switch p.wire {
	case pb.WireType_BYTES:
		if p.count > 1 {
			return point{}, errors.New("a bytes point is one run of bytes, without a count")
		}
		return p, nil
	case pb.WireType_BOOL:
		if p.count > 1 {
			return point{}, errors.New("a bool point is one bit, without a count")
		}
		if b := it.GetBitIndex(); b > 7 {
			return point{}, fmt.Errorf("a bool is one of a byte's bits, 0 to 7 (not %d)", b)
		} else if b > 0 {
			p.bit = int(b)
		}
		return p, nil
	case pb.WireType_STRING, pb.WireType_DATETIME:
		return point{}, fmt.Errorf("a CAN point is not read as %s", strings.ToLower(p.wire.String()))
	}
	size := drv.Size(p.wire)
	if size == 0 {
		return point{}, fmt.Errorf("a CAN point is not read as %s", strings.ToLower(p.wire.String()))
	}
	if end := p.offset + size*p.count; end > p.reach() {
		return point{}, fmt.Errorf("%s from byte %d needs bytes %d to %d: it carries at most %d", strings.TrimSpace(it.GetAddress()), p.offset, p.offset, end-1, p.reach())
	}
	return p, nil
}

// signalWire: a signal reads as a number, a bool (not zero) or a string (its value's description).
func (p point) signalWire() error {
	if p.count > 1 {
		return errors.New("a signal is one value, without a count")
	}
	switch p.wire {
	case pb.WireType_BYTES, pb.WireType_DATETIME:
		return fmt.Errorf("a signal is not read as %s: as a number, a bool or a string (its value's description)", strings.ToLower(p.wire.String()))
	}
	return nil
}

// busWire: the state reads as a string, the counters as numbers.
func (p point) busWire() error {
	if p.count > 1 {
		return errors.New("a bus value is one value, without a count")
	}
	if p.status == "state" {
		if p.wire != pb.WireType_STRING {
			return errors.New("bus:state is read as a string (active, warning, passive, bus-off, down)")
		}
		return nil
	}
	if drv.Size(p.wire) == 0 || p.wire == pb.WireType_BOOL || p.wire == pb.WireType_DATETIME {
		return fmt.Errorf("bus:%s is a count, read as a number", p.status)
	}
	return nil
}

func (p point) address() string {
	switch p.kind {
	case kindSignal:
		return p.message + "." + p.signal
	case kindBus:
		return "bus:" + p.status
	}
	base := p.src.k.String()
	if p.src.isTP {
		base = p.src.tp.String()
	}
	if p.whole {
		return base
	}
	return fmt.Sprintf("%s:%d", base, p.offset)
}
