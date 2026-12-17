// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package modbus is the gateway's Modbus client (TCP, TLS, UDP; RTU and ASCII on a serial port or tunnelled over TCP
// or UDP) on otfabric's go-modbus: addresses as people write them — the four data tables, and the device's FIFO
// queues, file records, identification, diagnostics, event counters and server id — the register codec (byte and word
// order, bits, strings), and go-modbus's batch planner, which reads neighbouring registers as one request.
package modbus

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Table is what an address reaches on a device: one of its four data tables, or one of its other functions.
type Table string

const (
	Coil          Table = "coil"
	DiscreteInput Table = "discrete-input"
	InputRegister Table = "input-register"
	HoldingReg    Table = "holding-register"
	// FIFOQueue: a queue of up to 31 registers, read with Read FIFO Queue (24) at its pointer register.
	FIFOQueue Table = "fifo-queue"
	// FileRecord: registers in a file (Read / Write File Record, 20 / 21), a file numbered 1–65535, records 0–9999.
	FileRecord Table = "file-record"
	// DeviceID: one object of Read Device Identification (43 / 14).
	DeviceID Table = "device-id"
	// ExceptionStatus: the eight exception status outputs (Read Exception Status, 7).
	ExceptionStatus Table = "exception-status"
	// Diagnostic: a counter, the diagnostic register or the loopback test of Diagnostics (8), or one of its commands.
	Diagnostic Table = "diagnostic"
	// CommEvent: the communication event counter (11) and log (12).
	CommEvent Table = "comm-event"
	// ServerID: Report Server ID (17).
	ServerID Table = "server-id"
)

func (t Table) bits() bool      { return t == Coil || t == DiscreteInput }
func (t Table) registers() bool { return t == InputRegister || t == HoldingReg || t == FileRecord }
func (t Table) planned() bool {
	return t == Coil || t == DiscreteInput || t == InputRegister || t == HoldingReg
}

// Limits per request (the Modbus specification): a read of registers or bits, and the registers one file record
// point holds (a read's answer carries at most 245 bytes: two per sub-request, two per register).
const (
	maxRegisters    = 125
	maxCoils        = 2000
	maxFileRegister = 121
	maxFIFO         = 31
)

// Address is a parsed point address.
type Address struct {
	// Unit: the unit the point's requests name; -1 is the connection's.
	Unit  int
	Table Table
	// Number: the 1-based number in a data table or of a FIFO queue's pointer register; a file record's record
	// (0-based); a device identification object's id; the length of a server id (-1: not named).
	Number int
	// File: a file record's file.
	File int
	// Name: a diagnostic's or communication event's value; a SunSpec point's path in its model.
	Name string
	// Instance: which of the device's instances of a SunSpec model (from 1).
	Instance int
}

func (a Address) String() string {
	s := ""
	if a.Unit >= 0 {
		s = strconv.Itoa(a.Unit) + "."
	}
	switch a.Table {
	case FileRecord:
		return fmt.Sprintf("%s%s:%d:%d", s, a.Table, a.File, a.Number)
	case DeviceID:
		if n, ok := objectNames[a.Number]; ok {
			return s + "device-id:" + n
		}
		return fmt.Sprintf("%sdevice-id:%d", s, a.Number)
	case ServerID:
		if a.Number >= 0 {
			return fmt.Sprintf("%sserver-id:%d", s, a.Number)
		}
		return s + string(a.Table)
	case ExceptionStatus:
		return s + string(a.Table)
	case Diagnostic, CommEvent:
		return s + string(a.Table) + ":" + a.Name
	case SunSpec:
		return sunspecString(s, a)
	}
	return fmt.Sprintf("%s%s:%d", s, a.Table, a.Number)
}

// objectNames are the standard device identification objects (basic 0–2, regular 3–6); 7–255 are named by number.
var objectNames = map[int]string{
	0: "vendor-name", 1: "product-code", 2: "revision", 3: "vendor-url", 4: "product-name", 5: "model-name", 6: "application-name",
}

// diagnostic is one Diagnostics (8) value or command: its sub-function, and whether it is read or written.
type diagnostic struct {
	sub     uint16
	command bool
	help    string
}

var diagnostics = map[string]diagnostic{
	"register":                 {0x02, false, "the diagnostic register"},
	"bus-messages":             {0x0B, false, "messages the device saw on the bus"},
	"bus-communication-errors": {0x0C, false, "messages with a CRC or LRC error"},
	"bus-exception-errors":     {0x0D, false, "exception responses the device sent"},
	"server-messages":          {0x0E, false, "messages addressed to the device"},
	"server-no-responses":      {0x0F, false, "messages the device did not answer (broadcasts among them)"},
	"server-naks":              {0x10, false, "Negative Acknowledge answers"},
	"server-busy":              {0x11, false, "Server Device Busy answers"},
	"character-overruns":       {0x12, false, "messages lost to a character overrun"},
	"loopback":                 {0x00, false, "true while the device echoes a Return Query Data test"},
	"restart-communications":   {0x01, true, "restarts the device's serial port (written true: its event log is cleared too)"},
	"ascii-delimiter":          {0x03, true, "the character an ASCII device ends a message with (written as its code)"},
	"force-listen-only":        {0x04, true, "the device stops answering until restart-communications is written"},
	"clear-counters":           {0x0A, true, "clears the counters and the diagnostic register"},
	"clear-overrun-counter":    {0x14, true, "clears the character overrun counter and its flag"},
}

// commEvents are the values of Get Comm Event Counter (11) and Get Comm Event Log (12).
var commEvents = map[string]string{
	"count": "the event counter", "status": "the status word (65535 while the device is busy)",
	"messages": "the message counter (12)", "log": "the whole log as a structure (12)",
}

var (
	unitPrefix  = `(?:(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.)?`
	tableForm   = regexp.MustCompile(`^` + unitPrefix + `(coil|discrete-input|input-register|holding-register|fifo-queue):([1-9]\d{0,4})$`)
	modiconForm = regexp.MustCompile(`^` + unitPrefix + `([0134])(\d{4,5})$`)
	fileForm    = regexp.MustCompile(`^` + unitPrefix + `file-record:([1-9]\d{0,4}):(0|[1-9]\d{0,3})$`)
	deviceForm  = regexp.MustCompile(`^` + unitPrefix + `device-id:([a-z-]+|0|[1-9]\d{0,2})$`)
	namedForm   = regexp.MustCompile(`^` + unitPrefix + `(exception-status|diagnostic:[a-z-]+|comm-event:[a-z]+)$`)
	serverForm  = regexp.MustCompile(`^` + unitPrefix + `server-id(?::(0|[1-9]\d{0,2}))?$`)
)

// maxServerID: the longest server id a Report Server ID answer leaves room for (251 bytes of data, the run indicator
// after it).
const maxServerID = 250

// ParseAddress reads `holding-register:1` or Modicon notation (40001 = holding register 1, 30010 = input register 10,
// 00005 = coil 5, 10003 = discrete input 3; six digits for numbers past 9 999), `fifo-queue:N`, `file-record:F:R`,
// `device-id:<object>`, `exception-status`, `diagnostic:<value>`, `comm-event:<value>`, `server-id[:<length>]` (the length
// of the device's server id, which places its run indicator) or a SunSpec point
// (`sunspec:<model>[/<instance>][:<path>]`, sunspec.go) — each after an optional `<unit>.` (`5.holding-register:1`:
// unit 5, whatever the connection's unit is).
func ParseAddress(s string) (Address, error) {
	unit := func(m string) int {
		if m == "" {
			return -1
		}
		n, _ := strconv.Atoi(m)
		return n
	}
	if m := tableForm.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[3])
		if n > 65536 {
			return Address{}, fmt.Errorf("%s: a Modbus number is at most 65536", s)
		}
		return Address{Unit: unit(m[1]), Table: Table(m[2]), Number: n}, nil
	}
	if m := modiconForm.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[3])
		if n < 1 || n > 65536 {
			return Address{}, fmt.Errorf("%s: the number after the table digit is 1 to 65536", s)
		}
		return Address{Unit: unit(m[1]), Table: map[string]Table{"0": Coil, "1": DiscreteInput, "3": InputRegister, "4": HoldingReg}[m[2]], Number: n}, nil
	}
	if m := fileForm.FindStringSubmatch(s); m != nil {
		f, _ := strconv.Atoi(m[2])
		r, _ := strconv.Atoi(m[3])
		if f > 65535 {
			return Address{}, fmt.Errorf("%s: a file is numbered 1 to 65535", s)
		}
		return Address{Unit: unit(m[1]), Table: FileRecord, File: f, Number: r}, nil
	}
	if m := deviceForm.FindStringSubmatch(s); m != nil {
		a := Address{Unit: unit(m[1]), Table: DeviceID, Number: -1}
		if n, err := strconv.Atoi(m[2]); err == nil {
			a.Number = n
		}
		for id, name := range objectNames {
			if name == m[2] {
				a.Number = id
			}
		}
		if a.Number < 0 || a.Number > 255 {
			return Address{}, fmt.Errorf("%s: an identification object is vendor-name, product-code, revision, vendor-url, product-name, model-name, application-name or 0 to 255", s)
		}
		return a, nil
	}
	if m := serverForm.FindStringSubmatch(s); m != nil {
		a := Address{Unit: unit(m[1]), Table: ServerID, Number: -1}
		if m[2] != "" {
			a.Number, _ = strconv.Atoi(m[2])
			if a.Number > maxServerID {
				return Address{}, fmt.Errorf("%s: a server id is at most %d bytes long", s, maxServerID)
			}
		}
		return a, nil
	}
	if m := namedForm.FindStringSubmatch(s); m != nil {
		t, name, _ := strings.Cut(m[2], ":")
		a := Address{Unit: unit(m[1]), Table: Table(t), Name: name}
		_, isDiag := diagnostics[name]
		if (a.Table == Diagnostic && !isDiag) || (a.Table == CommEvent && commEvents[name] == "") {
			return Address{}, fmt.Errorf("%s: %s has no %q", s, t, name)
		}
		return a, nil
	}
	if a, ok, err := parseSunSpec(s); ok {
		return a, err
	}
	return Address{}, fmt.Errorf("%q is not a Modbus address (e.g. holding-register:1, 40001, coil:5, 5.holding-register:1, file-record:1:0, device-id:vendor-name, sunspec:103:W)", s)
}

// writable: what a write reaches. A diagnostic command is written and never read.
func (a Address) writable() bool {
	return a.Table == Coil || a.Table == HoldingReg || a.Table == FileRecord || a.Table == SunSpec || (a.Table == Diagnostic && diagnostics[a.Name].command)
}

// width: how many registers (or bits) one element of an item takes; 0 for a point that is not registers.
func width(a Address, it *pb.Item) (int, error) {
	wt := it.GetWireType()
	cd, _, err := pointCodec(it)
	if err != nil {
		return 0, err
	}
	if cd != nil {
		if !a.Table.registers() {
			return 0, fmt.Errorf("a codec reads registers: holding or input registers, or a file record")
		}
		return codecWidth(cd), nil
	}
	switch a.Table {
	case Coil, DiscreteInput:
		if wt != pb.WireType_BOOL {
			return 0, fmt.Errorf("%s holds bits: read it as bool", a.Table)
		}
		return 1, nil
	case FIFOQueue:
		if wt != pb.WireType_UINT16 && wt != pb.WireType_INT16 {
			return 0, fmt.Errorf("a FIFO queue holds registers: read it as uint16 or int16, count the most it holds (1 to %d)", maxFIFO)
		}
		return 1, nil
	case SunSpec:
		return 0, checkSunSpec(a, it)
	case DeviceID:
		if wt != pb.WireType_STRING {
			return 0, fmt.Errorf("an identification object is text: read it as string")
		}
		return 0, nil
	case ServerID:
		if wt != pb.WireType_JSON && wt != pb.WireType_STRING && wt != pb.WireType_BYTES && wt != pb.WireType_BOOL {
			return 0, fmt.Errorf("the server id is read as json (all of it), string or bytes (its data) or bool (its run indicator)")
		}
		if wt == pb.WireType_BOOL && a.Number < 0 {
			return 0, fmt.Errorf("the run indicator is the byte after the device's server id: name the id's length (server-id:<length>)")
		}
		return 0, nil
	case CommEvent:
		if a.Name == "log" {
			if wt != pb.WireType_JSON {
				return 0, fmt.Errorf("the event log is a structure: read it as json")
			}
			return 0, nil
		}
		return oneRegister(it)
	case ExceptionStatus:
		if wt == pb.WireType_BOOL && it.GetBitIndex() > 7 {
			return 0, fmt.Errorf("bit %d: the exception status has bits 0 to 7", it.GetBitIndex())
		}
		return oneRegister(it)
	case Diagnostic:
		switch {
		case a.Name == "ascii-delimiter":
			if wt != pb.WireType_UINT8 && wt != pb.WireType_UINT16 {
				return 0, fmt.Errorf("diagnostic:ascii-delimiter is a character's code: write it as uint8")
			}
			return 0, nil
		case a.Name == "loopback" || diagnostics[a.Name].command:
			if wt != pb.WireType_BOOL {
				return 0, fmt.Errorf("diagnostic:%s is on/off: read or write it as bool", a.Name)
			}
			return 0, nil
		}
		return oneRegister(it)
	}
	switch wt {
	case pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8:
		if wt == pb.WireType_BOOL && it.GetBitIndex() > 15 {
			return 0, fmt.Errorf("bit %d: a register has bits 0 to 15", it.GetBitIndex())
		}
		return 1, nil
	case pb.WireType_STRING:
		if it.GetStringLength() == 0 {
			return 0, fmt.Errorf("a string point needs its length (characters)")
		}
		return (int(it.GetStringLength()) + 1) / 2, nil
	case pb.WireType_BYTES:
		if it.GetStringLength() == 0 {
			return 0, fmt.Errorf("a bytes point needs its length (bytes)")
		}
		return (int(it.GetStringLength()) + 1) / 2, nil
	case pb.WireType_DATETIME:
		return 0, fmt.Errorf("Modbus has no date/time type: read the registers as numbers")
	case pb.WireType_JSON:
		return 0, fmt.Errorf("registers hold numbers, text and bits: json is for the server id and the event log")
	}
	if n := drv.Size(wt); n > 0 {
		return n / 2, nil
	}
	return 0, fmt.Errorf("unknown wire type %s", wt)
}

// oneRegister: a 16-bit value (a counter, a status word) read as a number of up to 16 bits or one of its bits.
func oneRegister(it *pb.Item) (int, error) {
	switch it.GetWireType() {
	case pb.WireType_BOOL, pb.WireType_INT8, pb.WireType_UINT8, pb.WireType_INT16, pb.WireType_UINT16, pb.WireType_INT32,
		pb.WireType_UINT32, pb.WireType_INT64, pb.WireType_UINT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		if it.GetWireType() == pb.WireType_BOOL && it.GetBitIndex() > 15 {
			return 0, fmt.Errorf("bit %d: a 16-bit value has bits 0 to 15", it.GetBitIndex())
		}
		if drv.Count(it) > 1 {
			return 0, fmt.Errorf("a single value: count 1")
		}
		return 0, nil
	}
	return 0, fmt.Errorf("a 16-bit value: read it as a number or one of its bits (bool)")
}

// validate parses and checks an item: its address, and the registers (or bits) it takes.
func validate(it *pb.Item) (Address, int, error) {
	a, err := ParseAddress(it.GetAddress())
	if err != nil {
		return a, 0, err
	}
	w, err := width(a, it)
	if err != nil {
		return a, 0, err
	}
	total := w * drv.Count(it)
	switch a.Table {
	case FIFOQueue:
		if drv.Count(it) > maxFIFO {
			return a, 0, fmt.Errorf("a FIFO queue holds at most %d registers", maxFIFO)
		}
		return a, total, nil
	case FileRecord:
		if total > maxFileRegister {
			return a, 0, fmt.Errorf("%d registers in one file record point; one request carries at most %d", total, maxFileRegister)
		}
		if a.Number+total > 10000 {
			return a, 0, fmt.Errorf("runs past record 9999 of the file")
		}
		return a, total, nil
	}
	if !a.Table.planned() {
		if drv.Count(it) > 1 {
			return a, 0, fmt.Errorf("%s is a single value: count 1", a)
		}
		return a, 0, nil
	}
	limit := maxRegisters
	if a.Table.bits() {
		limit = maxCoils
	}
	if total > limit {
		return a, 0, fmt.Errorf("%d %s in one point; one request reads at most %d", total, unit(a.Table), limit)
	}
	if a.Number-1+total > 65536 {
		return a, 0, fmt.Errorf("runs past the end of the table")
	}
	return a, total, nil
}

func unit(t Table) string {
	if t.bits() {
		return "bits"
	}
	return "registers"
}
