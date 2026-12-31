// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package j1939bus is a node on a SAE J1939 network (engines, generators, trucks, machines) on otfabric's go-canbus: it
// claims an address and defends it, or only listens; it takes and sends messages of any length, splitting the long ones
// over frames as the transport protocols say (broadcast announce, a connection with its receiver, and the extended one
// for more than 1785 bytes); and it asks for a parameter group and answers when it is asked for one.
package j1939bus

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Addresses with a meaning of their own.
const (
	Null      = 0xFE // a node without an address
	Broadcast = 0xFF // everybody
)

// The parameter groups the network itself uses.
const (
	PGNETPData      = 0xC700
	PGNETPControl   = 0xC800
	PGNAck          = 0xE800
	PGNRequest      = 0xEA00
	PGNTPData       = 0xEB00
	PGNTPControl    = 0xEC00
	PGNAddressClaim = 0xEE00
	PGNCommanded    = 0xFED8
)

// MaxPGN is the highest parameter group number (18 bits).
const MaxPGN = 0x3FFFF

// Message is a parameter group as it was sent: by whom, to whom, and its bytes.
type Message struct {
	PGN      uint32
	Priority uint8
	Src, Dst uint8
	Data     []byte
	At       time.Time
}

// ToOne says whether a group is sent to one address (its number has room for it), and not to everybody.
func ToOne(pgn uint32) bool { return pgn>>8&0xFF < 0xF0 }

// ValidPGN says whether a number can be a parameter group's: one that is sent to an address ends in 00.
func ValidPGN(pgn uint32) bool { return pgn <= MaxPGN && (!ToOne(pgn) || pgn&0xFF == 0) }

// split takes a 29-bit identifier apart.
func split(id uint32) (priority uint8, pgn uint32, dst, src uint8) {
	priority, pgn, dst, src = uint8(id>>26&7), id>>8&MaxPGN, Broadcast, uint8(id)
	if ToOne(pgn) {
		dst, pgn = uint8(pgn), pgn&^0xFF
	}
	return priority, pgn, dst, src
}

// SplitID takes a 29-bit identifier apart: the parameter group and who sends it, as a CAN database names its messages.
func SplitID(id uint32) (pgn uint32, src uint8) {
	_, pgn, _, src = split(id)
	return pgn, src
}

func join(priority uint8, pgn uint32, dst, src uint8) uint32 {
	if ToOne(pgn) {
		pgn |= uint32(dst)
	}
	return uint32(priority&7)<<26 | pgn<<8 | uint32(src)
}

// Name is what a node is: who made it, what it does, its serial number. The lower of two keeps an address both want.
type Name uint64

// Identity is a Name in its fields.
type Identity struct {
	// Arbitrary: the node may take another address (128 to 247) when it loses the one it has.
	Arbitrary      bool   `json:"arbitrary"`
	IndustryGroup  uint8  `json:"industryGroup"`    // 0-7
	SystemInstance uint8  `json:"systemInstance"`   // 0-15
	System         uint8  `json:"system"`           // 0-127
	Function       uint8  `json:"function"`         // 0-255
	FuncInstance   uint8  `json:"functionInstance"` // 0-31
	ECUInstance    uint8  `json:"ecuInstance"`      // 0-7
	Manufacturer   uint16 `json:"manufacturer"`     // 0-2047
	IdentityNumber uint32 `json:"identityNumber"`   // 0-2097151
}

// Name packs the fields; a number too large for its field is an error.
func (i Identity) Name() (Name, error) {
	var n uint64
	var err error
	put := func(what string, v uint64, at, bits uint) {
		if v >= 1<<bits && err == nil {
			err = fmt.Errorf("the %s is 0 to %d, not %d", what, uint64(1)<<bits-1, v)
		}
		n |= v & (1<<bits - 1) << at
	}
	put("identity number", uint64(i.IdentityNumber), 0, 21)
	put("manufacturer code", uint64(i.Manufacturer), 21, 11)
	put("ECU instance", uint64(i.ECUInstance), 32, 3)
	put("function instance", uint64(i.FuncInstance), 35, 5)
	put("function", uint64(i.Function), 40, 8)
	put("vehicle system", uint64(i.System), 49, 7)
	put("vehicle system instance", uint64(i.SystemInstance), 56, 4)
	put("industry group", uint64(i.IndustryGroup), 60, 3)
	if i.Arbitrary {
		n |= 1 << 63
	}
	return Name(n), err
}

// Identity takes a Name apart.
func (n Name) Identity() Identity {
	get := func(at, bits uint) uint64 { return uint64(n) >> at & (1<<bits - 1) }
	return Identity{Arbitrary: get(63, 1) == 1, IndustryGroup: uint8(get(60, 3)), SystemInstance: uint8(get(56, 4)), System: uint8(get(49, 7)),
		Function: uint8(get(40, 8)), FuncInstance: uint8(get(35, 5)), ECUInstance: uint8(get(32, 3)), Manufacturer: uint16(get(21, 11)), IdentityNumber: uint32(get(0, 21))}
}

func (n Name) bytes() []byte { return binary.LittleEndian.AppendUint64(nil, uint64(n)) }

func nameOf(b []byte) Name { return Name(binary.LittleEndian.Uint64(b)) }

func putPGN(b []byte, pgn uint32) {
	b[0], b[1], b[2] = byte(pgn), byte(pgn>>8), byte(pgn>>16)
}

func pgnAt(b []byte) uint32 { return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 }
