// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// What an address names: a monitored point, a station function, or a file.
type kind int

const (
	kindPoint kind = iota
	kindFunction
	kindFile
)

// The station functions an address can name: each is run by writing it, and reads as when it last completed.
const (
	fnInterrogation        = "interrogation"
	fnCounterInterrogation = "counter-interrogation"
	fnClockSync            = "clock-sync"
	fnTest                 = "test"
	fnResetProcess         = "reset-process"
	// fnSwitchover moves data transfer to the next path of a redundancy group (IEC 104).
	fnSwitchover = "switchover"
	// fnDelay measures the line's transmission delay and sends it to the station (C_CD_NA_1, IEC 101).
	fnDelay = "delay"
)

var (
	pointForm    = regexp.MustCompile(`^(\d{1,5})/(\d{1,8}|\d{1,3}\.\d{1,3}\.\d{1,3})$`)
	functionForm = regexp.MustCompile(`^(\d{1,5})/(interrogation|counter-interrogation|clock-sync|test|reset-process|switchover|delay)$`)
	fileForm     = regexp.MustCompile(`^(\d{1,5})/file/(\d{1,8})/(\d{1,5})$`)
)

// addr is a parsed address.
type addr struct {
	kind kind
	ca   asdu.CommonAddr
	ioa  asdu.IOA
	fn   string // kindFunction
	name uint16 // kindFile: the name of file (NOF)
}

// key is the address as reports name it: "47/11", "47/clock-sync", "47/file/1000/3".
func (a addr) key() string {
	switch a.kind {
	case kindFunction:
		return fmt.Sprintf("%d/%s", a.ca, a.fn)
	case kindFile:
		return fmt.Sprintf("%d/file/%d/%d", a.ca, a.ioa, a.name)
	}
	return pointKey(a.ca, a.ioa)
}

func pointKey(ca asdu.CommonAddr, ioa asdu.IOA) string { return fmt.Sprintf("%d/%d", ca, ioa) }

const usage = "<common address>/<object address> (47/11 or 47/1.0.11), <common address>/<function> " +
	"(interrogation, counter-interrogation, clock-sync, test, reset-process, switchover, delay) or <common address>/file/<object address>/<name>"

// commonAddr is a station's common address: 1 to 65534, or 65535 (every station) where broadcast is allowed.
func commonAddr(s, address string, broadcast bool) (asdu.CommonAddr, error) {
	ca, _ := strconv.ParseUint(s, 10, 32)
	switch {
	case ca == 0 || ca > 65535:
		return 0, fmt.Errorf("%q: a station's common address is 1 to 65534", address)
	case ca == 65535 && !broadcast: // 65535 is the broadcast address (IEC 60870-5-101 7.2.4)
		return 0, fmt.Errorf("%q: 65535 addresses every station, which this does not allow", address)
	}
	return asdu.CommonAddr(ca), nil
}

// objectAddr is an information object address: 1 to 16777215, as a number or three octets.
func objectAddr(s, address string) (asdu.IOA, error) {
	var ioa uint64
	if parts := strings.Split(s, "."); len(parts) == 3 {
		for i, p := range parts {
			o, _ := strconv.ParseUint(p, 10, 32)
			if o > 255 {
				return 0, fmt.Errorf("%q: an octet is at most 255", address)
			}
			ioa |= o << (8 * uint(2-i))
		}
	} else {
		ioa, _ = strconv.ParseUint(s, 10, 32)
		if ioa > 16777215 {
			return 0, fmt.Errorf("%q: an object address is at most 16777215", address)
		}
	}
	if ioa == 0 { // the "irrelevant" address of station-wide commands (7.2.5), never a point
		return 0, fmt.Errorf("%q: an object address starts at 1 (0 is for commands to the whole station)", address)
	}
	return asdu.IOA(ioa), nil
}

// parse reads an address.
func parse(address string) (addr, error) {
	s := strings.TrimSpace(address)
	if m := pointForm.FindStringSubmatch(s); m != nil {
		ca, err := commonAddr(m[1], address, false)
		if err != nil {
			return addr{}, err
		}
		ioa, err := objectAddr(m[2], address)
		return addr{kind: kindPoint, ca: ca, ioa: ioa}, err
	}
	if m := functionForm.FindStringSubmatch(s); m != nil {
		// A test command, a switchover and a delay acquisition name one station; the others may go to every station at
		// once (IEC 60870-5-101 7.2.4).
		ca, err := commonAddr(m[1], address, m[2] != fnTest && m[2] != fnSwitchover && m[2] != fnDelay)
		return addr{kind: kindFunction, ca: ca, fn: m[2]}, err
	}
	if m := fileForm.FindStringSubmatch(s); m != nil {
		ca, err := commonAddr(m[1], address, false)
		if err != nil {
			return addr{}, err
		}
		ioa, err := objectAddr(m[2], address)
		if err != nil {
			return addr{}, err
		}
		name, _ := strconv.ParseUint(m[3], 10, 32)
		if name == 0 || name > 65535 {
			return addr{}, fmt.Errorf("%q: a file's name (NOF) is 1 to 65535", address)
		}
		return addr{kind: kindFile, ca: ca, ioa: ioa, name: uint16(name)}, nil
	}
	return addr{}, fmt.Errorf("%q is not a station's address: %s", address, usage)
}

// key is an address as reports name it ("47/1.0.11" is folded to "47/65547").
func key(address string) (string, error) {
	a, err := parse(address)
	if err != nil {
		return "", err
	}
	return a.key(), nil
}
