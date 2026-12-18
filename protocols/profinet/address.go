// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A point's address (edge-contract PROFINET_PATTERN; test/address-cases.json runs through both):
//
//	1.1/in · 1.1/in/0 · 1.1/in@2 · 2.1/out/0   a submodule's input or output data, a data item (from 0), the wire type at a byte
//	1.1/iops · 2.1/iocs · 1.1/record/0x10       the provider and consumer status; a record (index in decimal or 0x hex)
//	im0/orderId · 1.1/im1/tagFunction           an I&M field (of the device or a submodule); im0 … im4 alone: all, as JSON
//	diagnosis · alarms · 1.1/diagnosis          the diagnosis entries and each alarm the device sends (or a submodule's), as JSON
//	state · statistics · module-diff            the connection's state, its counters, the submodules reported as different
//	station/name · /ip · /mac · /signal         DCP: the name and address (written: set), the MAC, flash the LED
type kind int

const (
	kindIn kind = iota
	kindOut
	kindIOPS
	kindIOCS
	kindRecord
	kindIM
	kindDiagnosis
	kindAlarms
	kindState
	kindStatistics
	kindModuleDiff
	kindStation
)

type address struct {
	kind  kind
	at    slotSub
	hasAt bool
	item  int // a data item, -1 for the whole data
	byte  int // a byte offset, -1 for none
	index uint16
	im    int    // I&M record 0 … 4
	field string // an I&M field ("" for the whole record), or the station's name, ip, mac or signal
}

// The fields of each I&M record a point may name.
var imFields = [5][]string{
	{"vendorId", "orderId", "serialNumber", "hardwareRevision", "softwareRevision", "revisionCounter", "profileId", "profileType", "version", "supported"},
	{"tagFunction", "tagLocation"},
	{"date"},
	{"descriptor"},
	{"signature"},
}

const num = `(?:\d{1,5}|0x[0-9a-fA-F]{1,4})`

var (
	at      = `(` + num + `)\.(` + num + `)`
	reIO    = regexp.MustCompile(`^` + at + `/(in|out)(?:/(\d{1,4})|@(\d{1,4}))?$`)
	reXS    = regexp.MustCompile(`^` + at + `/(iops|iocs)$`)
	reRec   = regexp.MustCompile(`^` + at + `/record/(` + num + `)$`)
	reIM    = regexp.MustCompile(`^(?:` + at + `/)?im([0-4])(?:/([A-Za-z]+))?$`)
	reSub   = regexp.MustCompile(`^(?:` + at + `/)?(diagnosis|alarms)$`)
	reOther = regexp.MustCompile(`^(state|statistics|module-diff|station/(?:name|ip|mac|signal))$`)
)

const addressFor = "a submodule's data (1.1/in, 1.1/in/0, 1.1/in@2, 2.1/out/0), its status (1.1/iops, 2.1/iocs), a record " +
	"(1.1/record/0x10), an I&M field (im0/orderId, 1.1/im1/tagFunction), diagnosis, alarms, state, statistics, module-diff " +
	"or station/name, station/ip, station/mac, station/signal"

func number(s string) (uint64, error) {
	if strings.HasPrefix(s, "0x") {
		return strconv.ParseUint(s[2:], 16, 16)
	}
	return strconv.ParseUint(s, 10, 16)
}

func parseAt(slot, subslot string) (slotSub, error) {
	a, err := number(slot)
	if err != nil || a > 0x7FFF {
		return slotSub{}, fmt.Errorf("slot %s is not 0 to 32767", slot)
	}
	b, err := number(subslot)
	if err != nil {
		return slotSub{}, fmt.Errorf("subslot %s is not 0 to 65535", subslot)
	}
	return slotSub{uint16(a), uint16(b)}, nil
}

func parse(s string) (address, error) {
	s = strings.TrimSpace(s)
	a := address{item: -1, byte: -1}
	var err error
	switch {
	case reIO.MatchString(s):
		m := reIO.FindStringSubmatch(s)
		if a.at, err = parseAt(m[1], m[2]); err != nil {
			return a, err
		}
		a.hasAt, a.kind = true, kindIn
		if m[3] == "out" {
			a.kind = kindOut
		}
		if m[4] != "" {
			a.item, _ = strconv.Atoi(m[4])
		}
		if m[5] != "" {
			a.byte, _ = strconv.Atoi(m[5])
		}
	case reXS.MatchString(s):
		m := reXS.FindStringSubmatch(s)
		if a.at, err = parseAt(m[1], m[2]); err != nil {
			return a, err
		}
		a.hasAt, a.kind = true, kindIOPS
		if m[3] == "iocs" {
			a.kind = kindIOCS
		}
	case reRec.MatchString(s):
		m := reRec.FindStringSubmatch(s)
		if a.at, err = parseAt(m[1], m[2]); err != nil {
			return a, err
		}
		n, err := number(m[3])
		if err != nil {
			return a, fmt.Errorf("record index %s is not 0 to 0xFFFF", m[3])
		}
		a.hasAt, a.kind, a.index = true, kindRecord, uint16(n)
	case reIM.MatchString(s):
		m := reIM.FindStringSubmatch(s)
		if m[1] != "" {
			if a.at, err = parseAt(m[1], m[2]); err != nil {
				return a, err
			}
			a.hasAt = true
		}
		a.kind, a.im, a.field = kindIM, int(m[3][0]-'0'), m[4]
		if a.field != "" && !oneOf(imFields[a.im], a.field) {
			return a, fmt.Errorf("I&M%d has no field %q (%s)", a.im, a.field, strings.Join(imFields[a.im], ", "))
		}
	case reSub.MatchString(s):
		m := reSub.FindStringSubmatch(s)
		if m[1] != "" {
			if a.at, err = parseAt(m[1], m[2]); err != nil {
				return a, err
			}
			a.hasAt = true
		}
		a.kind = kindDiagnosis
		if m[3] == "alarms" {
			a.kind = kindAlarms
		}
	case reOther.MatchString(s):
		switch s {
		case "state":
			a.kind = kindState
		case "statistics":
			a.kind = kindStatistics
		case "module-diff":
			a.kind = kindModuleDiff
		default:
			a.kind, a.field = kindStation, strings.TrimPrefix(s, "station/")
		}
	default:
		return a, fmt.Errorf("%q is not %s", s, addressFor)
	}
	return a, nil
}

func oneOf(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// key is the address written the one way (decimal slot and subslot, a record index in hex).
func (a address) key() string {
	pre := ""
	if a.hasAt {
		pre = a.at.String() + "/"
	}
	switch a.kind {
	case kindIn, kindOut:
		s := pre + "in"
		if a.kind == kindOut {
			s = pre + "out"
		}
		switch {
		case a.item >= 0:
			s += "/" + strconv.Itoa(a.item)
		case a.byte >= 0:
			s += "@" + strconv.Itoa(a.byte)
		}
		return s
	case kindIOPS:
		return pre + "iops"
	case kindIOCS:
		return pre + "iocs"
	case kindRecord:
		return fmt.Sprintf("%srecord/%#x", pre, a.index)
	case kindIM:
		s := pre + "im" + strconv.Itoa(a.im)
		if a.field != "" {
			s += "/" + a.field
		}
		return s
	case kindDiagnosis:
		return pre + "diagnosis"
	case kindAlarms:
		return pre + "alarms"
	case kindState:
		return "state"
	case kindStatistics:
		return "statistics"
	case kindModuleDiff:
		return "module-diff"
	}
	return "station/" + a.field
}

var (
	numbers  = []pb.WireType{pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8, pb.WireType_INT16, pb.WireType_UINT16, pb.WireType_INT32, pb.WireType_UINT32, pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64}
	anyData  = append(append([]pb.WireType{}, numbers...), pb.WireType_STRING, pb.WireType_BYTES, pb.WireType_JSON)
	jsonOnly = []pb.WireType{pb.WireType_JSON, pb.WireType_STRING}
)

// wires: the wire types a point can be read as.
func (a address) wires() []pb.WireType {
	switch a.kind {
	case kindIn, kindOut:
		if a.item < 0 && a.byte < 0 {
			return []pb.WireType{pb.WireType_BYTES, pb.WireType_STRING}
		}
		return anyData
	case kindIOPS, kindIOCS:
		return []pb.WireType{pb.WireType_UINT8, pb.WireType_BOOL}
	case kindRecord:
		return anyData
	case kindIM:
		if a.field == "" {
			return jsonOnly
		}
		switch a.field {
		case "vendorId", "hardwareRevision", "revisionCounter", "profileId", "profileType", "supported":
			return []pb.WireType{pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_INT32, pb.WireType_UINT64, pb.WireType_INT64, pb.WireType_FLOAT64}
		case "signature":
			return []pb.WireType{pb.WireType_BYTES, pb.WireType_STRING}
		}
		return []pb.WireType{pb.WireType_STRING}
	case kindDiagnosis, kindAlarms, kindStatistics, kindModuleDiff:
		return jsonOnly
	case kindState:
		return []pb.WireType{pb.WireType_STRING}
	}
	if a.field == "signal" {
		return []pb.WireType{pb.WireType_BOOL}
	}
	return []pb.WireType{pb.WireType_STRING}
}

// writable: what a write may change.
func (a address) writable() bool {
	switch a.kind {
	case kindOut, kindRecord:
		return true
	case kindIM:
		return a.im > 0 && a.field != ""
	case kindStation:
		return a.field != "mac"
	}
	return false
}

// Command: how a write acts (driver.Commander). The station's DCP writes act on the device: signal (its LED flashes;
// a BOOL only says to) and a new name or IP suite. Outputs, records and I&M fields are values the device keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	a, err := parse(it.GetAddress())
	if err != nil || a.kind != kindStation {
		return drv.NotCommand
	}
	if a.field == "signal" {
		return drv.Trigger
	}
	return drv.Control
}
