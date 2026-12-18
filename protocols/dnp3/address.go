// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// How a point type is written: not at all, by control (CROB, set-point) or by a WRITE of its static object.
const (
	readOnly = iota
	control
	written
)

// kind is a DNP3 point type: its short name, the static group a read of one point asks for (0: the type has events
// only), the wire types it is read as, how it is written, and whether class polls leave it out (read on demand).
type kind struct {
	short  string
	group  uint8
	wires  []pb.WireType
	write  int
	polled bool
}

var (
	bits     = []pb.WireType{pb.WireType_BOOL}
	counts   = []pb.WireType{pb.WireType_UINT32, pb.WireType_INT32, pb.WireType_FLOAT64}
	analogs  = []pb.WireType{pb.WireType_FLOAT64, pb.WireType_FLOAT32, pb.WireType_INT32, pb.WireType_INT16}
	octets   = []pb.WireType{pb.WireType_STRING, pb.WireType_BYTES}
	attrWire = []pb.WireType{pb.WireType_STRING, pb.WireType_UINT32, pb.WireType_INT32, pb.WireType_FLOAT64, pb.WireType_DATETIME, pb.WireType_JSON, pb.WireType_BYTES}
)

var kinds = map[string]kind{
	"binary-input":         {"bi", 1, bits, readOnly, false},
	"double-bit":           {"dbi", 3, []pb.WireType{pb.WireType_BOOL, pb.WireType_UINT8}, readOnly, false},
	"binary-output":        {"bo", 10, bits, control, false},
	"binary-command-event": {"bce", 0, bits, readOnly, false},
	"counter":              {"ctr", 20, counts, readOnly, false},
	"frozen-counter":       {"fc", 21, counts, readOnly, false},
	"analog-input":         {"ai", 30, analogs, readOnly, false},
	"frozen-analog-input":  {"fai", 31, analogs, readOnly, false},
	"analog-deadband":      {"db", 34, analogs, written, true},
	"analog-output":        {"ao", 40, analogs, control, false},
	"analog-command-event": {"ace", 0, analogs, readOnly, false},
	"time-interval":        {"ti", 50, []pb.WireType{pb.WireType_DATETIME, pb.WireType_JSON}, readOnly, true},
	"bcd":                  {"bcd", 101, []pb.WireType{pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT64}, readOnly, false},
	"unsigned-integer":     {"ui", 102, []pb.WireType{pb.WireType_UINT8, pb.WireType_UINT32}, readOnly, false},
	"octet-string":         {"os", 110, octets, written, false},
	"virtual-terminal":     {"vt", 0, octets, written, false},
	"security-statistic":   {"ss", 121, []pb.WireType{pb.WireType_UINT32}, readOnly, false},
	"master-statistic":     {"ms", 0, []pb.WireType{pb.WireType_UINT32}, readOnly, true},
	"internal-indication":  {"iin", 0, bits, readOnly, false},
}

// kindNames: each kind of point as a person reads it, its folder's name when browsing.
var kindNames = map[string]string{
	"binary-input": "Binary inputs", "double-bit": "Double-bit inputs", "binary-output": "Binary outputs",
	"binary-command-event": "Binary command events", "counter": "Counters", "frozen-counter": "Frozen counters",
	"analog-input": "Analog inputs", "frozen-analog-input": "Frozen analog inputs", "analog-deadband": "Analog deadbands",
	"analog-output": "Analog outputs", "analog-command-event": "Analog command events", "time-interval": "Time intervals",
	"bcd": "BCD values", "unsigned-integer": "Unsigned integers", "octet-string": "Octet strings",
	"virtual-terminal": "Virtual terminals", "security-statistic": "Security statistics", "master-statistic": "Master statistics",
	"internal-indication": "Internal indications",
}

// byShort: a short name's long one.
var byShort = func() map[string]string {
	m := map[string]string{}
	for long, k := range kinds {
		m[k.short] = long
	}
	return m
}()

// Operations: written to run a function of the outstation; read back as the last outcome.
var operations = map[string][]pb.WireType{
	"integrity-poll": bits, "event-poll": {pb.WireType_BOOL, pb.WireType_UINT8},
	"time-sync":    {pb.WireType_BOOL, pb.WireType_STRING, pb.WireType_DATETIME},
	"cold-restart": {pb.WireType_BOOL, pb.WireType_UINT32}, "warm-restart": {pb.WireType_BOOL, pb.WireType_UINT32},
	"clear-restart": bits, "enable-unsolicited": {pb.WireType_BOOL, pb.WireType_UINT8}, "disable-unsolicited": {pb.WireType_BOOL, pb.WireType_UINT8},
	"save-config": bits, "initialize-data": bits,
	"start-application": {pb.WireType_STRING}, "stop-application": {pb.WireType_STRING}, "initialize-application": {pb.WireType_STRING},
	"activate-config": {pb.WireType_STRING, pb.WireType_JSON},
}

// Operations on a type of point (all of them, or one index): freezes and class assignment.
var targeted = map[string][]pb.WireType{
	"freeze": bits, "freeze-clear": bits, "freeze-no-ack": bits, "freeze-clear-no-ack": bits,
	"freeze-at-time": {pb.WireType_DATETIME, pb.WireType_JSON}, "assign-class": {pb.WireType_UINT8},
}

// What is frozen: counters into frozen counters, analog inputs into frozen analog inputs.
var freezable = map[string]bool{"counter": true, "analog-input": true}

// What a class can be assigned to: the types with a static group whose events are classed.
var classable = map[string]bool{"binary-input": true, "double-bit": true, "binary-output": true, "counter": true, "frozen-counter": true,
	"analog-input": true, "frozen-analog-input": true, "analog-output": true, "octet-string": true, "security-statistic": true}

// Files of the outstation's file system, by path.
var fileForms = map[string][]pb.WireType{
	"file": {pb.WireType_STRING, pb.WireType_BYTES, pb.WireType_JSON}, "directory": {pb.WireType_JSON}, "delete-file": bits,
}

var (
	pointForm  = regexp.MustCompile(`^([a-z-]+):(\d{1,5})$`)
	attrForm   = regexp.MustCompile(`^attribute:(?:(0|[1-9]\d{0,4})\.)?([1-9]\d{0,2})$`)
	targetForm = regexp.MustCompile(`^([a-z-]+):([a-z-]+)(?::(\d{1,5}))?$`)
	pathForm   = regexp.MustCompile(`^(?i:(file|directory|delete-file)):(\S.*)$`)
	iinForm    = regexp.MustCompile(`^(\d|1[0-5])$`)
)

// address is a parsed address: a point (long type and index), an attribute (set and variation), a file path, or an
// operation (with the type and index it targets).
type address struct {
	op       string
	long     string
	index    uint32
	hasIndex bool
	set      uint16
	path     string
}

// key: the address in one spelling, for the reports kept by point.
func (a address) key() string {
	switch {
	case a.op != "" && a.long == "":
		return a.op
	case a.op != "":
		if a.hasIndex {
			return fmt.Sprintf("%s:%s:%d", a.op, a.long, a.index)
		}
		return a.op + ":" + a.long
	case a.long == "attribute":
		if a.set > 0 {
			return fmt.Sprintf("attribute:%d.%d", a.set, a.index)
		}
		return fmt.Sprintf("attribute:%d", a.index)
	case a.path != "":
		return a.long + ":" + a.path
	}
	return fmt.Sprintf("%s:%d", kinds[a.long].short, a.index)
}

// normal: the address as Validate gives it back.
func (a address) normal() string {
	if a.op == "" && a.path == "" && a.long != "attribute" {
		return fmt.Sprintf("%s:%d", a.long, a.index)
	}
	return a.key()
}

// wires: the wire types the address is read or written as.
func (a address) wires() []pb.WireType {
	switch {
	case a.op != "" && a.long == "":
		return operations[a.op]
	case a.op != "":
		return targeted[a.op]
	case a.long == "attribute":
		return attrWire
	case a.path != "":
		return fileForms[a.long]
	}
	return kinds[a.long].wires
}

func longOf(t string) (string, bool) {
	if l, ok := byShort[t]; ok {
		t = l
	}
	_, ok := kinds[t]
	return t, ok
}

func index(s string) (uint32, error) {
	n, _ := strconv.Atoi(s)
	if n > 65535 {
		return 0, errors.New("an index is at most 65535")
	}
	return uint32(n), nil
}

const forms = "a point (analog-input:0, binary-input:3, counter:1…), attribute:252, file:/path, or an operation (integrity-poll, freeze:counter…)"

// parse reads an address, or says why it is not one.
func parse(raw string) (address, error) {
	s := strings.TrimSpace(raw)
	if m := pathForm.FindStringSubmatch(s); m != nil {
		return address{long: strings.ToLower(m[1]), path: m[2]}, nil
	}
	s = strings.ToLower(s)
	if _, ok := operations[s]; ok {
		return address{op: s}, nil
	}
	if m := attrForm.FindStringSubmatch(s); m != nil {
		set, _ := strconv.Atoi(m[1])
		v, _ := strconv.Atoi(m[2])
		if set > 65535 || v > 253 {
			return address{}, fmt.Errorf("%q: an attribute is set 0–65535 and variation 1–253", raw)
		}
		return address{long: "attribute", set: uint16(set), index: uint32(v)}, nil
	}
	if m := pointForm.FindStringSubmatch(s); m != nil {
		long, ok := longOf(m[1])
		if !ok {
			return address{}, fmt.Errorf("%q: %s is not a point type (%s)", raw, m[1], pointTypes)
		}
		n, err := index(m[2])
		if err != nil {
			return address{}, fmt.Errorf("%q: %w", raw, err)
		}
		if long == "internal-indication" && !iinForm.MatchString(m[2]) {
			return address{}, fmt.Errorf("%q: an internal indication is bit 0 (IIN1.0) to 15 (IIN2.7)", raw)
		}
		return address{long: long, index: n, hasIndex: true}, nil
	}
	if m := targetForm.FindStringSubmatch(s); m != nil {
		if _, ok := targeted[m[1]]; ok {
			long, ok := longOf(m[2])
			allowed := classable
			if m[1] != "assign-class" {
				allowed = freezable
			}
			if !ok || !allowed[long] {
				return address{}, fmt.Errorf("%q: %s does not apply to %s", raw, m[1], m[2])
			}
			a := address{op: m[1], long: long}
			if m[3] != "" {
				n, err := index(m[3])
				if err != nil {
					return address{}, fmt.Errorf("%q: %w", raw, err)
				}
				a.index, a.hasIndex = n, true
			}
			return a, nil
		}
	}
	return address{}, fmt.Errorf("%q is not a DNP3 address: %s", raw, forms)
}

const pointTypes = "binary-input, double-bit, binary-output, binary-command-event, counter, frozen-counter, analog-input, frozen-analog-input, " +
	"analog-deadband, analog-output, analog-command-event, time-interval, bcd, unsigned-integer, octet-string, virtual-terminal, " +
	"security-statistic, master-statistic, internal-indication"

// Command: how a write acts (driver.Commander). An operation runs a function of the outstation (a poll, a freeze, a
// restart, a time synchronization; a BOOL only says to run it); an output is operated by a control (CROB, analog
// output command); a file is written and a virtual terminal sent a message. A WRITE of a static object (a deadband,
// an octet string, a device attribute) sets a value the outstation keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	a, err := parse(it.GetAddress())
	switch {
	case err != nil:
		return drv.NotCommand
	case a.op != "":
		return drv.Trigger
	case a.path != "", a.long == "virtual-terminal", a.long != "attribute" && kinds[a.long].write == control:
		return drv.Control
	}
	return drv.NotCommand
}
