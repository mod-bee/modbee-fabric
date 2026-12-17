// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// What an address names.
type kind int

const (
	kindPoint          kind = iota // an information object: an indication, a set of measurands, a fault location
	kindMeasurand                  // one measurand of a set (ASDU 3 or 9)
	kindGeneric                    // a generic data entry
	kindDisturbances               // a function type's list of recorded disturbances
	kindDisturbance                // one recorded disturbance
	kindFunction                   // interrogation, generic-interrogation, clock-sync: run when written
	kindIdentification             // the relay's identification (ASDU 5)
)

// The functions a write runs; each reads as when it last completed.
const (
	fnInterrogation        = "interrogation"
	fnGenericInterrogation = "generic-interrogation"
	fnClockSync            = "clock-sync"
)

// The forms (edge-contract IEC103_ADDRESS): function type and information number 0-255, a measurand of a set 1-127, a
// generic group and entry 0-255, a fault number 0-65535.
const (
	octet = `(25[0-5]|2[0-4]\d|1?\d?\d)`
	u16   = `(6553[0-5]|655[0-2]\d|65[0-4]\d{2}|6[0-4]\d{3}|[1-5]\d{4}|\d{1,4})`
)

var (
	pointForm        = regexp.MustCompile(`^` + octet + `/` + octet + `(?:/(12[0-7]|1[01]\d|[1-9]\d?))?$`)
	genericForm      = regexp.MustCompile(`^generic/` + octet + `/` + octet + `$`)
	disturbancesForm = regexp.MustCompile(`^` + octet + `/disturbances$`)
	disturbanceForm  = regexp.MustCompile(`^` + octet + `/disturbance/` + u16 + `$`)
)

type addr struct {
	kind  kind
	fun   uint8
	inf   uint8
	index int    // kindMeasurand: 1-based
	group uint8  // kindGeneric
	entry uint8  // kindGeneric
	fan   uint16 // kindDisturbance
	fn    string // kindFunction
}

const usage = "<function type>/<information number> (160/16), <function type>/<information number>/<measurand> (160/148/2), " +
	"generic/<group>/<entry>, <function type>/disturbances, <function type>/disturbance/<fault number>, interrogation, " +
	"generic-interrogation, clock-sync or identification"

func num(s string) int { n, _ := strconv.Atoi(s); return n }

func parse(address string) (addr, error) {
	s := strings.TrimSpace(address)
	switch s {
	case fnInterrogation, fnGenericInterrogation, fnClockSync:
		return addr{kind: kindFunction, fn: s}, nil
	case "identification":
		return addr{kind: kindIdentification}, nil
	}
	if m := pointForm.FindStringSubmatch(s); m != nil {
		a := addr{kind: kindPoint, fun: uint8(num(m[1])), inf: uint8(num(m[2]))}
		if m[3] != "" {
			a.kind, a.index = kindMeasurand, num(m[3])
		}
		return a, nil
	}
	if m := genericForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindGeneric, group: uint8(num(m[1])), entry: uint8(num(m[2]))}, nil
	}
	if m := disturbancesForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindDisturbances, fun: uint8(num(m[1]))}, nil
	}
	if m := disturbanceForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindDisturbance, fun: uint8(num(m[1])), fan: uint16(num(m[2]))}, nil
	}
	return addr{}, fmt.Errorf("%q is not an IEC 103 address: %s", address, usage)
}

func pointKey(fun, inf uint8) string { return fmt.Sprintf("%d/%d", fun, inf) }

func (a addr) key() string {
	switch a.kind {
	case kindPoint:
		return pointKey(a.fun, a.inf)
	case kindMeasurand:
		return fmt.Sprintf("%d/%d/%d", a.fun, a.inf, a.index)
	case kindGeneric:
		return fmt.Sprintf("generic/%d/%d", a.group, a.entry)
	case kindDisturbances:
		return fmt.Sprintf("%d/disturbances", a.fun)
	case kindDisturbance:
		return fmt.Sprintf("%d/disturbance/%d", a.fun, a.fan)
	case kindFunction:
		return a.fn
	}
	return "identification"
}
