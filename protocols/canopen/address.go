// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/otfabric/go-canopen/lss"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The parts of an address, assembled into the catalog's pattern (edge-contract FIELD_PROTOCOLS 'canopen').
const (
	nodePart    = `(?:[1-9]|[1-9][0-9]|1[01][0-9]|12[0-7])`
	anyNodePart = `(?::(?:0|` + nodePart + `))?`
	// groupPart is a USDO group address (CANopen FD): 128 to 255.
	groupPart   = `(?:12[89]|1[3-9][0-9]|2[0-4][0-9]|25[0-5])`
	indexPart   = `(?:0[xX][0-9A-Fa-f]{1,4}|[0-9]{1,4}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5])`
	subPart     = `(?:0[xX][0-9A-Fa-f]{1,2}|[0-9]{1,2}|1[0-9]{2}|2[0-4][0-9]|25[0-5])`
	objectPart  = indexPart + `/` + subPart
	pdoNumPart  = `(?:[1-9]|[1-9][0-9]|[1-4][0-9]{2}|50[0-9]|51[0-2])`
	countPart   = `(?:\[[1-9]\])?`
	hex32Part   = `0[xX][0-9A-Fa-f]{1,8}`
	lssAddrPart = hex32Part + `\.` + hex32Part + `\.` + hex32Part + `\.` + hex32Part
)

// The CANopen data types a point reads, and how many bytes one value takes (0: a RECORD or string, to the data's end).
var typeBytes = map[string]int{
	"BOOLEAN": 1, "UNSIGNED8": 1, "INTEGER8": 1, "UNSIGNED16": 2, "INTEGER16": 2, "UNSIGNED24": 3, "INTEGER24": 3,
	"UNSIGNED32": 4, "INTEGER32": 4, "REAL32": 4, "UNSIGNED40": 5, "INTEGER40": 5, "UNSIGNED48": 6, "INTEGER48": 6,
	"TIME_OF_DAY": 6, "TIME_DIFFERENCE": 6, "UNSIGNED56": 7, "INTEGER56": 7, "UNSIGNED64": 8, "INTEGER64": 8, "REAL64": 8,
	"RECORD": 0, "OCTET_STRING": 0, "VISIBLE_STRING": 0, "UNICODE_STRING": 0,
}

// typeNames are typeBytes' names in the order the catalog lists them.
var typeNames = []string{
	"BOOLEAN", "UNSIGNED8", "UNSIGNED16", "UNSIGNED24", "UNSIGNED32", "UNSIGNED40", "UNSIGNED48", "UNSIGNED56", "UNSIGNED64",
	"INTEGER8", "INTEGER16", "INTEGER24", "INTEGER32", "INTEGER40", "INTEGER48", "INTEGER56", "INTEGER64", "REAL32", "REAL64",
	"VISIBLE_STRING", "UNICODE_STRING", "OCTET_STRING", "RECORD", "TIME_OF_DAY", "TIME_DIFFERENCE",
}

// upTo is a pattern of the decimal numbers 0 to max (max < 100).
func upTo(max int) string {
	if max < 10 {
		return fmt.Sprintf("[0-%d]", max)
	}
	tens, ones := max/10, max%10
	alt := []string{"[0-9]"}
	switch {
	case tens == 2:
		alt = append(alt, "1[0-9]")
	case tens > 2:
		alt = append(alt, fmt.Sprintf("[1-%d][0-9]", tens-1))
	}
	alt = append(alt, fmt.Sprintf("%d[0-%d]", tens, ones))
	return "(?:" + strings.Join(alt, "|") + ")"
}

// pdoBytes is how many bytes a PDO carries: 8 in a classical CAN frame, 64 in CANopen FD.
const (
	pdoBytes   = 8
	pdoBytesFD = 64
)

// pdoValuePart is a PDO value's optional position and its type: the byte a value starts at is one it fits from in a
// CANopen FD PDO (an UNSIGNED16 from byte 0 to 62, …), a bit is a BOOLEAN's only, and a RECORD or string runs from its
// byte to the PDO's end. [n] values in a row, and a classical PDO's 8 bytes, are bounded by the driver (tagOf).
var pdoValuePart = func() string {
	alt := []string{`:` + upTo(pdoBytesFD-1) + `\.[0-7]:BOOLEAN`}
	bySize := map[int][]string{}
	for _, n := range typeNames {
		bySize[typeBytes[n]] = append(bySize[typeBytes[n]], n)
	}
	for _, size := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8} {
		if names := bySize[size]; len(names) > 0 {
			last := pdoBytesFD - max(size, 1)
			alt = append(alt, `:`+upTo(last)+`:(?:`+strings.Join(names, "|")+`)`)
		}
	}
	alt = append(alt, `:(?:`+strings.Join(typeNames, "|")+`)`)
	return `(?:` + strings.Join(alt, "|") + `)` + countPart
}()

// addressForm is the catalog's pattern: every kind of CANopen point, with node-IDs 1 to 127 (0 or none: every node, for
// the bus-wide ones), a 16-bit index, an 8-bit sub-index, PDOs 1 to 512.
var addressForm = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`SDO:(?:` + nodePart + `(?:/` + nodePart + `)?|0|` + groupPart + `):` + objectPart + `:(?:` + strings.Join(typeNames, "|") + `)` + countPart,
	`(?:RECEIVE|TRANSMIT)_PDO_` + pdoNumPart + `:` + nodePart + `(?:` + pdoValuePart +
		`|:` + objectPart + `:(?:` + strings.Join(typeNames, "|") + `)` + countPart + `|:CONFIG)`,
	`(?:NMT|HEARTBEAT|EMCY)` + anyNodePart,
	`(?:GUARD|NODE):` + nodePart,
	`PROGRAM:` + nodePart + `(?::(?:[1-9]|[1-9][0-9]|1[0-9]{2}|2[0-4][0-9]|25[0-4]))?`,
	`DRIVE:` + nodePart + `:(?:STATE|MODE|POSITION|VELOCITY|TORQUE|FAULT|HOME|HALT)`,
	`SYNC`, `TIME`,
	`LSS:(?:` + lssAddrPart + `:(?:NODE_ID|BIT_TIMING)|UNCONFIGURED|ASSIGN|BIT_TIMING)`,
}, "|") + `)$`)

type kind int

const (
	kindSDO       kind = iota
	kindPDO            // a value from a byte of a PDO
	kindPDOObject      // an object a PDO maps, or an MPDO carries
	kindPDOConfig      // a PDO's configuration (communication parameter and mapping)
	kindHeartbeat
	kindNMT
	kindEMCY
	kindGuard
	kindNode
	kindProgram
	kindDrive
	kindSync
	kindTime
	kindLSS
)

// point is an item's address, read.
type point struct {
	kind     kind
	node     int
	answer   int // an SDO point's answering node (node unless the address names another)
	index    int
	subIndex int
	transmit bool // a TPDO (else an RPDO)
	pdo      int  // the PDO's number, 1 to 512
	// positioned: the PDO address names the byte (byteOffset) its value starts at, and a BOOLEAN's its bit (bitOffset).
	positioned bool
	byteOffset int
	bitOffset  int
	dataType   string
	elements   int
	wire       pb.WireType
	program    int    // PROGRAM's program number
	what       string // DRIVE's value; LSS's operation (NODE_ID, BIT_TIMING, UNCONFIGURED, ASSIGN)
	lssAddress *lss.Address
}

func number(s string, bits int) int {
	var n uint64
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		n, _ = strconv.ParseUint(s[2:], 16, bits)
	} else {
		n, _ = strconv.ParseUint(s, 10, bits)
	}
	return int(n)
}

// object reads index/subIndex.
func object(s string) (int, int) {
	i, sub, _ := strings.Cut(s, "/")
	return number(i, 16), number(sub, 8)
}

// typed reads TYPE or TYPE[n] into the point.
func (p *point) typed(s string) {
	name, count, _ := strings.Cut(s, "[")
	p.dataType = name
	if count != "" {
		p.elements = int(count[0] - '0')
	}
}

// parse reads an address addressForm accepted into a point.
func parse(a string) point {
	f := strings.Split(a, ":")
	p := point{}
	switch head := f[0]; {
	case head == "SDO":
		node, answer, found := strings.Cut(f[1], "/")
		p.kind, p.node = kindSDO, number(node, 8)
		p.answer = p.node
		if found {
			p.answer = number(answer, 8)
		}
		p.index, p.subIndex = object(f[2])
		p.typed(f[3])
	case strings.Contains(head, "_PDO_"):
		p.transmit = strings.HasPrefix(head, "TRANSMIT")
		p.pdo = number(head[strings.LastIndex(head, "_")+1:], 16)
		p.node = number(f[1], 8)
		rest := f[2:]
		switch {
		case len(rest) == 1 && rest[0] == "CONFIG":
			p.kind = kindPDOConfig
		case len(rest) == 2 && strings.Contains(rest[0], "/"):
			p.kind = kindPDOObject
			p.index, p.subIndex = object(rest[0])
			p.typed(rest[1])
		default:
			p.kind = kindPDO
			if len(rest) == 2 {
				p.positioned = true
				b, bit, found := strings.Cut(rest[0], ".")
				p.byteOffset = number(b, 8)
				if found {
					p.bitOffset = number(bit, 8)
				}
			}
			p.typed(rest[len(rest)-1])
		}
	case head == "NMT" || head == "HEARTBEAT" || head == "EMCY":
		p.kind = map[string]kind{"NMT": kindNMT, "HEARTBEAT": kindHeartbeat, "EMCY": kindEMCY}[head]
		if len(f) > 1 {
			p.node = number(f[1], 8)
		}
	case head == "GUARD" || head == "NODE":
		p.kind = kindGuard
		if head == "NODE" {
			p.kind = kindNode
		}
		p.node = number(f[1], 8)
	case head == "PROGRAM":
		p.kind, p.node, p.program = kindProgram, number(f[1], 8), 1
		if len(f) > 2 {
			p.program = number(f[2], 8)
		}
	case head == "DRIVE":
		p.kind, p.node, p.what = kindDrive, number(f[1], 8), f[2]
	case head == "SYNC":
		p.kind = kindSync
	case head == "TIME":
		p.kind = kindTime
	case head == "LSS":
		p.kind, p.what = kindLSS, f[len(f)-1]
		if len(f) == 3 {
			parts := strings.Split(f[1], ".")
			n := func(i int) uint32 { return uint32(number(parts[i], 32)) }
			p.lssAddress = &lss.Address{Vendor: n(0), Product: n(1), Revision: n(2), Serial: n(3)}
		}
	}
	return p
}

// tagOf reads an item's address and checks its wire type and count against the data the address names.
func tagOf(it *pb.Item) (point, error) {
	a := strings.TrimSpace(it.GetAddress())
	if !addressForm.MatchString(a) {
		return point{}, fmt.Errorf("%q is not a CANopen point: SDO:node:index/subIndex:TYPE (SDO:5:0x1018/1:UNSIGNED32), "+
			"TRANSMIT_PDO_1:node[:byte]:TYPE, TRANSMIT_PDO_1:node:index/subIndex:TYPE or TRANSMIT_PDO_1:node:CONFIG (or RECEIVE_, 1 to 512), "+
			"HEARTBEAT[:node], NMT[:node], EMCY[:node], GUARD:node, NODE:node, PROGRAM:node, DRIVE:node:STATE, SYNC, TIME or LSS:…", it.GetAddress())
	}
	p := parse(a)
	p.wire = it.GetWireType()
	if p.multi() {
		if p.wire != pb.WireType_JSON || drv.Count(it) > 1 || p.elements > 1 {
			return point{}, errors.New("an SDO point of every node (0) or a group (128 to 255) reads as json, each node's value by its node-ID, one value each")
		}
		p.elements = 1
		return p, nil
	}
	if w, ok := wires[p.kind]; ok {
		if drv.Count(it) > 1 {
			return point{}, fmt.Errorf("a %s point is one value, without a count", kindNames[p.kind])
		}
		if !w(p) {
			return point{}, fmt.Errorf("a %s point is not read as %s", kindNames[p.kind], strings.ToLower(p.wire.String()))
		}
		return p, nil
	}
	if p.elements == 0 {
		p.elements = 1
		if n := drv.Count(it); n > 1 {
			p.elements = n
		}
	} else if n := drv.Count(it); n > 1 && n != p.elements {
		return point{}, fmt.Errorf("the address says [%d] and the point's count %d: one of them", p.elements, n)
	}
	if p.elements > 9 {
		return point{}, fmt.Errorf("at most 9 values in a row ([n]), not %d", p.elements)
	}
	if err := wireFits(p.dataType, p.wire, p.elements); err != nil {
		return point{}, err
	}
	if p.kind == kindPDO {
		if bits := fixedBits(p.dataType) * p.elements; bits > 0 && p.byteOffset*8+p.bitOffset+bits > pdoBytesFD*8 {
			return point{}, fmt.Errorf("%d x %s from byte %d runs past a PDO's %d bytes", p.elements, p.dataType, p.byteOffset, pdoBytesFD)
		}
	}
	return p, nil
}

var kindNames = map[kind]string{
	kindPDOConfig: "PDO configuration", kindHeartbeat: "heartbeat", kindNMT: "NMT", kindEMCY: "EMCY", kindGuard: "node guarding",
	kindNode: "NODE", kindProgram: "PROGRAM", kindDrive: "DRIVE", kindSync: "SYNC", kindTime: "TIME", kindLSS: "LSS",
}

func numericWire(w pb.WireType) bool {
	switch w {
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64,
		pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64, pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return true
	}
	return false
}

func integerWire(w pb.WireType) bool {
	return numericWire(w) && w != pb.WireType_FLOAT32 && w != pb.WireType_FLOAT64
}

// stateWire: a state or code read as json, its name or its number.
func stateWire(p point) bool {
	return p.wire == pb.WireType_JSON || p.wire == pb.WireType_STRING || integerWire(p.wire)
}

// wires are the wire types of the points that are not data of a type: what each can be read as.
var wires = map[kind]func(point) bool{
	kindPDOConfig: func(p point) bool { return p.wire == pb.WireType_JSON },
	kindHeartbeat: stateWire, kindNMT: stateWire, kindEMCY: stateWire, kindGuard: stateWire,
	kindNode:    func(p point) bool { return p.wire == pb.WireType_JSON || p.wire == pb.WireType_STRING },
	kindProgram: func(p point) bool { return p.wire == pb.WireType_BYTES },
	kindDrive: func(p point) bool {
		switch p.what {
		case "STATE", "MODE":
			return stateWire(p)
		case "HALT":
			return p.wire == pb.WireType_BOOL
		}
		return numericWire(p.wire)
	},
	kindSync: func(p point) bool { return p.wire == pb.WireType_JSON || integerWire(p.wire) },
	kindTime: func(p point) bool {
		return p.wire == pb.WireType_JSON || p.wire == pb.WireType_STRING || p.wire == pb.WireType_DATETIME ||
			p.wire == pb.WireType_INT64 || p.wire == pb.WireType_UINT64
	},
	kindLSS: func(p point) bool {
		if p.what == "UNCONFIGURED" || p.what == "ASSIGN" {
			return p.wire == pb.WireType_JSON || integerWire(p.wire)
		}
		return integerWire(p.wire)
	},
}

// fixedBits is how many bits one value of a data type takes in a PDO (a BOOLEAN one, as a PDO maps it), or 0 for a
// RECORD or string, which runs to the PDO's end.
func fixedBits(dataType string) int {
	if dataType == "BOOLEAN" {
		return 1
	}
	return typeBytes[dataType] * 8
}

// wireFits says whether a data type's value can be given as the wire type.
func wireFits(dataType string, w pb.WireType, elements int) error {
	ok := false
	switch {
	case dataType == "BOOLEAN":
		ok = w == pb.WireType_BOOL || numericWire(w)
	case dataType == "RECORD":
		ok = w == pb.WireType_BYTES && elements == 1
	case dataType == "OCTET_STRING":
		ok = (w == pb.WireType_STRING || w == pb.WireType_BYTES) && elements == 1
	case strings.HasSuffix(dataType, "_STRING"):
		ok = w == pb.WireType_STRING && elements == 1
	case dataType == "TIME_OF_DAY":
		ok = w == pb.WireType_DATETIME || w == pb.WireType_STRING || w == pb.WireType_INT64 || w == pb.WireType_UINT64
	case dataType == "TIME_DIFFERENCE":
		ok = w == pb.WireType_INT64 || w == pb.WireType_UINT64 || w == pb.WireType_FLOAT64
	default: // the integers and reals
		ok = numericWire(w)
	}
	if !ok {
		return fmt.Errorf("a %s is not read as %s", dataType, strings.ToLower(w.String()))
	}
	return nil
}

// multi says whether an SDO point names every node (0) or a USDO group (128 to 255) rather than one node.
func (p point) multi() bool { return p.kind == kindSDO && (p.node == 0 || p.node > 127) }

// pdoName is a PDO's name in an address: TRANSMIT_PDO_1 … RECEIVE_PDO_512.
func pdoName(transmit bool, n int) string {
	if transmit {
		return "TRANSMIT_PDO_" + strconv.Itoa(n)
	}
	return "RECEIVE_PDO_" + strconv.Itoa(n)
}

func typeSuffix(p point) string {
	if p.elements > 1 {
		return fmt.Sprintf("%s[%d]", p.dataType, p.elements)
	}
	return p.dataType
}

// address is the point's address as it is saved (normalised): also the key its values are kept under.
func (p point) address() string {
	switch p.kind {
	case kindSDO:
		node := strconv.Itoa(p.node)
		if p.answer != p.node {
			node += "/" + strconv.Itoa(p.answer)
		}
		return fmt.Sprintf("SDO:%s:0x%04X/%d:%s", node, p.index, p.subIndex, typeSuffix(p))
	case kindPDO:
		position := ""
		if p.positioned {
			position = ":" + strconv.Itoa(p.byteOffset)
			if p.bitOffset > 0 {
				position += "." + strconv.Itoa(p.bitOffset)
			}
		}
		return fmt.Sprintf("%s:%d%s:%s", pdoName(p.transmit, p.pdo), p.node, position, typeSuffix(p))
	case kindPDOObject:
		return fmt.Sprintf("%s:%d:0x%04X/%d:%s", pdoName(p.transmit, p.pdo), p.node, p.index, p.subIndex, typeSuffix(p))
	case kindPDOConfig:
		return fmt.Sprintf("%s:%d:CONFIG", pdoName(p.transmit, p.pdo), p.node)
	case kindHeartbeat, kindNMT, kindEMCY:
		name := map[kind]string{kindHeartbeat: "HEARTBEAT", kindNMT: "NMT", kindEMCY: "EMCY"}[p.kind]
		if p.node == 0 {
			return name
		}
		return fmt.Sprintf("%s:%d", name, p.node)
	case kindGuard:
		return fmt.Sprintf("GUARD:%d", p.node)
	case kindNode:
		return fmt.Sprintf("NODE:%d", p.node)
	case kindProgram:
		if p.program == 1 {
			return fmt.Sprintf("PROGRAM:%d", p.node)
		}
		return fmt.Sprintf("PROGRAM:%d:%d", p.node, p.program)
	case kindDrive:
		return fmt.Sprintf("DRIVE:%d:%s", p.node, p.what)
	case kindSync:
		return "SYNC"
	case kindTime:
		return "TIME"
	}
	if p.lssAddress != nil {
		return fmt.Sprintf("LSS:%s:%s", lssText(*p.lssAddress), p.what)
	}
	return "LSS:" + p.what
}

// lssText is an LSS address as an address writes it: vendor.product.revision.serial in hex.
func lssText(a lss.Address) string {
	return fmt.Sprintf("0x%X.0x%X.0x%X.0x%X", a.Vendor, a.Product, a.Revision, a.Serial)
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := tagOf(it)
	if err != nil {
		return "", err
	}
	return p.address(), nil
}

// errReadOnly and errWriteOnly are a point's refusals of a write or a read.
var (
	errReadOnly  = errors.New("this point is read, not written")
	errWriteOnly = errors.New("this point is written, not read")
)

// Command: how a write acts (driver.Commander). SYNC is sent when written (a BOOL only says to); TIME, an NMT
// command, a node's STORE/RESTORE/CONFIGURE/BOOT, a program download, an LSS operation and a drive's STATE command
// (ENABLE, QUICK_STOP, FAULT_RESET …) act with the value written. SDO and PDO values, a PDO's configuration and a
// drive's mode and targets are values the node keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	p, err := tagOf(it)
	if err != nil {
		return drv.NotCommand
	}
	switch p.kind {
	case kindSync:
		return drv.Trigger
	case kindTime, kindNMT, kindNode, kindProgram, kindLSS:
		return drv.Control
	case kindDrive:
		if p.what == "STATE" {
			return drv.Control
		}
	}
	return drv.NotCommand
}
