// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// What a point addresses: a Logix tag by name, a CIP attribute of any object, bytes of the I/O connection's images,
// a parameter of its EDS, its reset, or which project the controller runs.
type kind int

const (
	kindTag kind = iota
	kindAttr
	kindIO
	kindParam
	kindReset
	kindProgram
)

// The CIP type each wire type reads a tag as (a JSON point is a structure: no atomic type).
var cipType = map[pb.WireType]cip.DataType{
	pb.WireType_BOOL: cip.TypeBOOL, pb.WireType_INT8: cip.TypeSINT, pb.WireType_INT16: cip.TypeINT, pb.WireType_INT32: cip.TypeDINT,
	pb.WireType_INT64: cip.TypeLINT, pb.WireType_UINT8: cip.TypeUSINT, pb.WireType_UINT16: cip.TypeUINT, pb.WireType_UINT32: cip.TypeUDINT,
	pb.WireType_UINT64: cip.TypeULINT, pb.WireType_FLOAT32: cip.TypeREAL, pb.WireType_FLOAT64: cip.TypeLREAL, pb.WireType_STRING: cip.TypeSTRING,
	pb.WireType_JSON: 0,
}

// typeName is a CIP type as people know it (DINT).
var typeName = map[pb.WireType]string{
	pb.WireType_BOOL: "BOOL", pb.WireType_INT8: "SINT", pb.WireType_INT16: "INT", pb.WireType_INT32: "DINT", pb.WireType_INT64: "LINT",
	pb.WireType_UINT8: "USINT", pb.WireType_UINT16: "UINT", pb.WireType_UINT32: "UDINT", pb.WireType_UINT64: "ULINT",
	pb.WireType_FLOAT32: "REAL", pb.WireType_FLOAT64: "LREAL", pb.WireType_STRING: "STRING",
}

const (
	maxIndex  = 999_999_999 // nine digits, as the catalog's pattern takes them
	maxOffset = 65535       // an assembly holds at most 65535 octets
)

var (
	program   = regexp.MustCompile(`^(?i:program):([A-Za-z_][A-Za-z0-9_]*)\.`)
	lastElem  = regexp.MustCompile(`^(.+)\[(\d+)\]$`)
	tooLong   = regexp.MustCompile(`[\[,]\d{10,}[\],]`)
	bitOf     = regexp.MustCompile(`^(.+)\.(\d+)$`)
	attrAddr  = regexp.MustCompile(`^@(\d{1,5}|0[xX][0-9a-fA-F]{1,4})/(\d{1,10}|0[xX][0-9a-fA-F]{1,8})(?:/(\d{1,5}|0[xX][0-9a-fA-F]{1,4}))?$`)
	paramAddr = regexp.MustCompile(`^@[Pp][Aa][Rr][Aa][Mm]([1-9]\d{0,4})$`)
	resetAddr = regexp.MustCompile(`^@[Rr][Ee][Ss][Ee][Tt]$`)
	projAddr  = regexp.MustCompile(`^@[Pp][Rr][Oo][Gg][Rr][Aa][Mm]$`)
	ioAddr    = regexp.MustCompile(`^([IiOo]):(?:([Rr][Uu][Nn])|(\d+)(?:\.(\d+))?)$`)
)

// point is an address taken apart.
type point struct {
	kind  kind
	wire  pb.WireType
	count int

	// A tag: the path read (an integer's bit taken off), the CIP type it reads as (0 for a structure), the bit of an
	// integer (-1 for none). A BOOL point whose path ends in one index may be an element of a BOOL array, which Logix
	// keeps as DWORDs: base is the path without that index, index the element.
	tag   string
	typ   cip.DataType
	bit   int
	base  string
	index int

	// A CIP attribute: its object and attribute (-1: all of the instance's attributes).
	class     cip.Class
	instance  uint32
	attribute int

	// A parameter of the connection's EDS (its ParamN).
	param int

	// The I/O images: the output (O->T) or input (T->O) image, the octet offset, or the run/idle flag.
	output bool
	offset int
	run    bool
}

// parse takes a point's address apart, and says why when it cannot.
func parse(it *pb.Item) (point, error) {
	a := strings.TrimSpace(it.GetAddress())
	w := it.GetWireType()
	var p point
	var err error
	switch {
	case paramAddr.MatchString(a):
		p = point{kind: kindParam, wire: w, count: drv.Count(it), param: atoi(paramAddr.FindStringSubmatch(a)[1]), bit: -1, attribute: -1}
		if w == pb.WireType_JSON || w == pb.WireType_DATETIME {
			return point{}, fmt.Errorf("%q is not read as %s", a, strings.ToLower(w.String()))
		}
	case resetAddr.MatchString(a):
		if drv.Count(it) > 1 || (drv.Size(w) == 0 && w != pb.WireType_STRING) || w == pb.WireType_BOOL {
			return point{}, fmt.Errorf("%q is the device's reset: write 0 (restart) or 1 (back to factory defaults) as a number, or restart or factory-defaults as text", a)
		}
		p = point{kind: kindReset, wire: w, count: 1, bit: -1, attribute: -1}
	case projAddr.MatchString(a):
		if w != pb.WireType_STRING || drv.Count(it) > 1 {
			return point{}, fmt.Errorf("%q is one text", a)
		}
		p = point{kind: kindProgram, wire: w, count: 1, bit: -1, attribute: -1}
	case strings.HasPrefix(a, "@"):
		p, err = parseAttr(a, w, drv.Count(it))
	case ioAddr.MatchString(a):
		p, err = parseIO(a, it)
	default:
		p, err = parseTag(a, it)
	}
	if err != nil {
		return point{}, err
	}
	// A BOOL item with a bit index is the protocol's own bit: the bit of the integer (or octets) the address names.
	if b := it.GetBitIndex(); b >= 0 && w == pb.WireType_BOOL {
		switch {
		case p.bit >= 0 || p.run:
			return point{}, fmt.Errorf("%q names its bit already", a)
		case b > 63 || p.count > 1:
			return point{}, fmt.Errorf("%q: bit %d of one integer: a bit is 0 to 63", a, b)
		}
		p.bit, p.base, p.index = int(b), "", -1
	}
	return p, nil
}

func parseTag(a string, it *pb.Item) (point, error) {
	w, n := it.GetWireType(), drv.Count(it)
	if strings.ContainsAny(a, " \t") {
		return point{}, fmt.Errorf("%q: a tag name has no spaces", a)
	}
	if tooLong.MatchString(a) {
		return point{}, fmt.Errorf("%q: an array index is at most %d", a, maxIndex)
	}
	tp, err := ablogix.ParseTag(a)
	if err != nil || (strings.HasPrefix(strings.ToLower(a), "program:") && !program.MatchString(a)) {
		if strings.Contains(a, "][") {
			return point{}, fmt.Errorf("%q: the indexes of a many-dimensional array go in one pair of brackets (Grid[2,3])", a)
		}
		return point{}, fmt.Errorf("%q is not a tag name (Pump1_Speed, Counts[4], Grid[2,3], Recipe.Steps[2].Temp, Flags.3, Program:MainProgram.Level)", a)
	}
	t, ok := cipType[w]
	if !ok {
		return point{}, fmt.Errorf("a Logix tag is not read as %s", strings.ToLower(w.String()))
	}
	p := point{kind: kindTag, wire: w, count: n, tag: a, typ: t, bit: tp.Bit, index: -1}
	if tp.Bit >= 0 {
		if n > 1 {
			return point{}, fmt.Errorf("%q is one bit: it has no elements to count", a)
		}
		if w == pb.WireType_STRING || w == pb.WireType_JSON {
			return point{}, fmt.Errorf("%q is a bit: read it as a bool or a number", a)
		}
		p.tag = bitOf.FindStringSubmatch(a)[1]
		return p, nil
	}
	if m := lastElem.FindStringSubmatch(a); m != nil {
		p.base, p.index = m[1], atoi(m[2])
		if n > 1 && p.index+n-1 > maxIndex {
			return point{}, fmt.Errorf("%q: elements %d to %d: an array index is at most %d", a, p.index, p.index+n-1, maxIndex)
		}
	} else if w == pb.WireType_BOOL && n > 1 {
		p.base, p.index = a, 0
	}
	return p, nil
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// number is a decimal or 0x-hex number of the address.
func number(s string) uint64 {
	if strings.HasPrefix(strings.ToLower(s), "0x") {
		n, _ := strconv.ParseUint(s[2:], 16, 64)
		return n
	}
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

func parseAttr(a string, w pb.WireType, n int) (point, error) {
	m := attrAddr.FindStringSubmatch(a)
	if m == nil {
		return point{}, fmt.Errorf("%q is not a CIP attribute (@class/instance/attribute, e.g. @1/1/7, or @class/instance for all of them)", a)
	}
	class, inst := number(m[1]), number(m[2])
	switch {
	case class == 0 || class > 0xFFFF:
		return point{}, fmt.Errorf("%q: a class is 1 to 65535", a)
	case inst > 0xFFFFFFFF:
		return point{}, fmt.Errorf("%q: an instance is at most 4294967295", a)
	}
	p := point{kind: kindAttr, wire: w, count: n, class: cip.Class(class), instance: uint32(inst), attribute: -1, bit: -1}
	if m[3] != "" {
		at := number(m[3])
		if at == 0 || at > 0xFFFF {
			return point{}, fmt.Errorf("%q: an attribute is 1 to 65535", a)
		}
		p.attribute = int(at)
	}
	if err := fixedOrText(a, w, true); err != nil {
		return point{}, err
	}
	return p, nil
}

func parseIO(a string, it *pb.Item) (point, error) {
	m := ioAddr.FindStringSubmatch(a)
	w, n := it.GetWireType(), drv.Count(it)
	p := point{kind: kindIO, wire: w, count: n, output: strings.EqualFold(m[1], "O"), bit: -1}
	if m[2] != "" {
		if w == pb.WireType_STRING || w == pb.WireType_BYTES || w == pb.WireType_JSON || n > 1 {
			return point{}, fmt.Errorf("%q is the run/idle flag: read it as a bool or a number", a)
		}
		p.run = true
		return p, nil
	}
	p.offset = atoi(m[3])
	if len(m[3]) > 5 || p.offset > maxOffset {
		return point{}, fmt.Errorf("%q: an offset in an assembly is at most %d", a, maxOffset)
	}
	if m[4] != "" {
		p.bit = atoi(m[4])
		switch {
		case len(m[4]) > 2 || p.bit > 63:
			return point{}, fmt.Errorf("%q: a bit is 0 to 63, counted from the octet at the offset", a)
		case n > 1 || w == pb.WireType_STRING || w == pb.WireType_BYTES || w == pb.WireType_JSON:
			return point{}, fmt.Errorf("%q is one bit: read it as a bool or a number", a)
		}
		return p, nil
	}
	if err := fixedOrText(a, w, false); err != nil {
		return point{}, err
	}
	return p, nil
}

// fixedOrText: the wire types an attribute or an assembly holds — numbers, bools, octets and (an attribute) text.
func fixedOrText(a string, w pb.WireType, text bool) error {
	switch {
	case w == pb.WireType_BYTES, drv.Size(w) > 0 && w != pb.WireType_DATETIME:
		return nil
	case w == pb.WireType_STRING && text:
		return nil
	}
	return fmt.Errorf("%q is not read as %s", a, strings.ToLower(w.String()))
}

// Command: how a write acts (driver.Commander). @reset resets the device (a restart, or back to factory defaults):
// the value written says which. A tag's, a CIP attribute's, an EDS parameter's and an output's write sets a value.
func (Protocol) Command(it *pb.Item) drv.Command {
	if p, err := parse(it); err == nil && p.kind == kindReset {
		return drv.Control
	}
	return drv.NotCommand
}
