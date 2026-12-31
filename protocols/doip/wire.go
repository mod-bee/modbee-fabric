// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package doip carries a vehicle's diagnostics over Ethernet (DoIP, ISO 13400-2): the tester's side (Dial, Find), which
// the UDS driver asks control units through, and the vehicle's side (Listen), which the gateway's own control unit
// answers through. What is asked and answered is UDS (ISO 14229), which this package does not read.
package doip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

const (
	// Port is where a vehicle answers, over TCP and UDP; TLSPort where it answers encrypted.
	Port    = 13400
	TLSPort = 3496
	// Everybody is the functional address of all the control units with emissions diagnostics.
	Everybody uint16 = 0xE000
	// MaxMessage is the longest diagnostic message this package takes or sends.
	MaxMessage = 1 << 20
)

// The versions in a message's first byte: the standard's edition, and the one for who does not know the vehicle's yet.
const (
	version2012 = 0x02
	version2019 = 0x03
	versionAny  = 0xFF
)

// The messages (payload types).
const (
	msgRefused     = 0x0000
	msgIdentify    = 0x0001
	msgIdentifyEID = 0x0002
	msgIdentifyVIN = 0x0003
	msgVehicle     = 0x0004
	msgActivate    = 0x0005
	msgActivated   = 0x0006
	msgAlive       = 0x0007
	msgAliveYes    = 0x0008
	msgStatus      = 0x4001
	msgStatusIs    = 0x4002
	msgPower       = 0x4003
	msgPowerIs     = 0x4004
	msgDiagnostic  = 0x8001
	msgTaken       = 0x8002
	msgNotTaken    = 0x8003
)

// Why a message is refused by its header (msgRefused).
const (
	badPattern = 0
	badType    = 1
	badSize    = 2
	badLength  = 4
)

// Why a diagnostic message is not taken (msgNotTaken).
const (
	badSource     = 2
	badTarget     = 3
	badTooLarge   = 4
	badUnreached  = 6
	headerRefused = 0x100 // not the standard's: the whole message was refused, for this and the reason
)

var (
	// ErrClosed: the connection was closed here.
	ErrClosed = errors.New("the connection to the vehicle is closed")
	// ErrTimeout: the vehicle did not take a message in time.
	ErrTimeout = errors.New("the vehicle does not take the message")
	// ErrNoUnit: the vehicle has no such control unit, or does not reach it.
	ErrNoUnit = errors.New("the vehicle does not reach the control unit")

	errPattern = errors.New("not a DoIP message")
	errSize    = errors.New("the message is too long")
)

func message(version byte, kind uint16, parts ...[]byte) []byte {
	b := []byte{version, ^version, byte(kind >> 8), byte(kind), 0, 0, 0, 0}
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.BigEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

func known(version byte) bool {
	return version >= 0x01 && version <= version2019 || version == versionAny
}

// header reads a message's first eight bytes.
func header(b []byte) (kind uint16, length uint32, err error) {
	if b[0] != ^b[1] || !known(b[0]) {
		return 0, 0, errPattern
	}
	return binary.BigEndian.Uint16(b[2:]), binary.BigEndian.Uint32(b[4:]), nil
}

// receive reads one message off a stream. One that is longer than most is read over, and errSize says so.
func receive(r io.Reader, most int) (version byte, kind uint16, payload []byte, err error) {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, 0, nil, err
	}
	kind, n, err := header(h[:])
	if err != nil {
		return 0, 0, nil, err
	}
	if int64(n) > int64(most) {
		if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
			return 0, 0, nil, err
		}
		return h[0], kind, nil, errSize
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(r, payload)
	return h[0], kind, payload, err
}

func two(a uint16) []byte { return binary.BigEndian.AppendUint16(nil, a) }

var addressForm = regexp.MustCompile(`(?i)^(?:0x)?([0-9a-f]{4})$`)

// ParseAddress reads a logical address: four hexadecimal digits.
func ParseAddress(s string) (uint16, error) {
	m := addressForm.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("a logical address is four hexadecimal digits (1001), not %q", s)
	}
	n, _ := strconv.ParseUint(m[1], 16, 16)
	if n == 0 {
		return 0, errors.New("0000 is nobody's logical address")
	}
	return uint16(n), nil
}

// IsTester says whether a logical address is one the standard gives testers outside the vehicle.
func IsTester(a uint16) bool { return a >= 0x0E00 && a <= 0x0FFF }
