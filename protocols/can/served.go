// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"errors"
	"fmt"
	"strings"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/candb"
	"github.com/otfabric/go-canbus/isotp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Database reads a CAN database (DBC, KCD or AUTOSAR ARXML) as a CAN connection does.
func Database(text string) (*candb.Database, error) { return parseDatabase(text) }

// Served is one value the gateway's CAN transmitter (internal/canserver) lays into the frames it sends from a tag, or
// takes from the frames it receives, laid out as this driver reads and writes the same address: a value at a byte of an
// identifier's frames (or a CAN XL priority's), a signal of the database, or the bytes of an ISO-TP message.
type Served struct {
	p point
	m *candb.Message
	s *candb.Signal
}

// FrameKey names the frames of a value: an identifier (Ext: 29-bit) or a CAN XL priority (XL, with its VCID).
type FrameKey struct {
	ID   uint32
	Ext  bool
	XL   bool
	VCID uint8
}

func (k FrameKey) String() string { return key{id: k.ID, ext: k.Ext, xl: k.XL, vcid: k.VCID}.String() }

// TPLink names an ISO-TP link: the identifiers it sends (TX) and receives (RX) on, and its addressing.
type TPLink struct {
	TX, RX         uint32
	Ext            bool
	Mode           isotp.Addressing
	TxAddr, RxAddr byte
}

func (k TPLink) String() string {
	return tpKey{tx: k.TX, rx: k.RX, ext: k.Ext, mode: k.Mode, txAddr: k.TxAddr, rxAddr: k.RxAddr}.String()
}

// Config is the link's ISO-TP settings for a server role: padding, CAN FD frames and their bit rate switch.
func (k TPLink) Config(padding, fd, brs bool) isotp.Config {
	return isotp.Config{TxID: canbus.ID(k.TX), RxID: canbus.ID(k.RX), ExtendedIDs: k.Ext, Addressing: k.Mode,
		TxAddress: k.TxAddr, RxAddress: k.RxAddr, FD: fd, BRS: brs, Padding: padding}
}

// Serve reads a value's address (0x123:2, 0x18FEF100:3, xl:0x123:4, Message.Signal, isotp:0x7E0/0x7E8) with its wire
// type ("uint16", "float32", "bool", "bytes"…; a signal's comes from the database), its bit (a bool's, 0..7) and its byte
// order (little: Intel). A server serves values: not the bus's own points.
func Serve(address, wire string, bit int, little bool, db *candb.Database) (*Served, error) {
	p, err := parse(address)
	if err != nil {
		return nil, err
	}
	w, ok := pb.WireType_value[strings.ToUpper(strings.TrimSpace(wire))]
	if !ok && p.kind != kindSignal {
		return nil, fmt.Errorf("%q is not a wire type", wire)
	}
	if p.kind == kindBus {
		return nil, fmt.Errorf("%s is the bus's own value: a transmitter serves tags", strings.TrimSpace(address))
	}
	s := &Served{}
	if p.kind == kindSignal {
		if db == nil {
			return nil, fmt.Errorf("%s names a signal, and there is no CAN database", strings.TrimSpace(address))
		}
		if s.m = db.MessageByName(p.message); s.m == nil {
			return nil, fmt.Errorf("the CAN database has no message %s", p.message)
		}
		if s.s = s.m.Signal(p.signal); s.s == nil {
			return nil, fmt.Errorf("the CAN database's message %s has no signal %s", p.message, p.signal)
		}
		p.src = source{k: messageKey(s.m)}
		w = int32(signalWire(s.s))
	}
	it := &pb.Item{Address: address, WireType: pb.WireType(w), BitIndex: -1}
	if bit > 0 {
		it.BitIndex = int32(bit)
	}
	if !little {
		it.ByteOrder = pb.ByteOrder_BIG
	}
	tp, err := tagOf(it, little)
	if err != nil {
		return nil, err
	}
	tp.src = p.src
	s.p = tp
	if drv.Count(it) > 1 {
		return nil, errors.New("a served value is one value")
	}
	return s, nil
}

// Signal: the value is a signal of the database (its message's frames carry it).
func (s *Served) Signal() bool { return s.s != nil }

// Frame is the frames the value is in (ok false: it is in an ISO-TP link's messages).
func (s *Served) Frame() (FrameKey, bool) {
	if s.p.src.isTP {
		return FrameKey{}, false
	}
	k := s.p.src.k
	return FrameKey{ID: k.id, Ext: k.ext, XL: k.xl, VCID: k.vcid}, true
}

// Link is the ISO-TP link the value's messages travel on (ok false: it is in frames).
func (s *Served) Link() (TPLink, bool) {
	if !s.p.src.isTP {
		return TPLink{}, false
	}
	k := s.p.src.tp
	return TPLink{TX: k.tx, RX: k.rx, Ext: k.ext, Mode: k.mode, TxAddr: k.txAddr, RxAddr: k.rxAddr}, true
}

// Message is the database's message of a signal (its length, CAN FD and cycle time), or nil.
func (s *Served) Message() *candb.Message { return s.m }

// Cycle is the cycle time the database gives the value's message (0: none, or not a signal).
func (s *Served) Cycle() time.Duration {
	if s.m == nil {
		return 0
	}
	return time.Duration(s.m.CycleTime) * time.Millisecond
}

// Limit is the most bytes the value's carrier holds: a CAN FD frame's 64, a CAN XL frame's 2048, an ISO-TP message's
// 4095.
func (s *Served) Limit() int { return s.p.reach() }

// Lay is a payload with the value laid over base (its other bytes kept): a signal encoded as the database lays it out,
// a value at its byte as the driver writes it.
func (s *Served) Lay(base []byte, v any) ([]byte, error) {
	if s.s != nil {
		raw, err := rawOf(s.s, v)
		if err != nil {
			return nil, err
		}
		if len(base) < s.m.Length {
			b := make([]byte, s.m.Length)
			copy(b, base)
			base = b
		}
		return setSignal(s.m, s.s, base, raw)
	}
	return encode(s.p, base, v, s.p.reach())
}

// Take is the value in a payload, as the driver reads it (a signal as the database decodes it).
func (s *Served) Take(data []byte) (any, error) {
	if s.s != nil {
		if !active(s.m, s.s, data) {
			return nil, fmt.Errorf("the frame does not carry %s (its multiplexer selects another)", s.s.Name)
		}
		return signalValue(s.p, s.s, data)
	}
	return decode(s.p, data)
}

// Layout is how a value lies in a payload that is no frame's (a J1939 message): from which byte, as which wire type.
type Layout struct {
	Offset, Count, Bit int
	Wire               pb.WireType
	Big                bool
}

func (l Layout) point() point {
	return point{offset: l.Offset, wire: l.Wire, count: max(l.Count, 1), bit: l.Bit, little: !l.Big}
}

// Decode takes the value out of a payload.
func (l Layout) Decode(data []byte) (any, error) { return decode(l.point(), data) }

// Encode lays a value over a payload of at most limit bytes.
func (l Layout) Encode(base []byte, v any, limit int) ([]byte, error) {
	return encode(l.point(), base, v, limit)
}

// Active says whether a payload carries a signal: each multiplexer switch above it selects it.
func Active(m *candb.Message, s *candb.Signal, data []byte) bool { return active(m, s, data) }

// Switch is a multiplexed message's own multiplexer switch, nil for one that is not multiplexed.
func Switch(m *candb.Message) *candb.Signal { return topSwitch(m) }

// SignalValue is a signal's value in a payload as a wire type reads it.
func SignalValue(s *candb.Signal, w pb.WireType, data []byte) (any, error) {
	return signalValue(point{wire: w}, s, data)
}

// LaySignal lays a signal's value over a payload of its message.
func LaySignal(m *candb.Message, s *candb.Signal, base []byte, v any) ([]byte, error) {
	raw, err := rawOf(s, v)
	if err != nil {
		return nil, err
	}
	return setSignal(m, s, base, raw)
}

// SignalWire is the wire type a signal reads as by itself.
func SignalWire(s *candb.Signal) pb.WireType { return signalWire(s) }

// DescribeSignal is a signal as a browse shows it.
func DescribeSignal(s *candb.Signal) string { return describe(s) }
