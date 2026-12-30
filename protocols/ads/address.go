// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	// ident is an IEC identifier, index the element of an array (its bounds may be negative, its dimensions several).
	ident = `[A-Za-z_][A-Za-z0-9_]{0,254}`
	index = `\[-?\d{1,9}(?:,-?\d{1,9}){0,7}\]`
	part  = ident + `\^?(?:` + index + `)*\^?`

	// maxCount: the most values in a row one point holds.
	maxCount = 10000
	// maxText: the most characters a text at an index group and offset has.
	maxText = 4096
)

var (
	// symbolForm: a variable by its name in the PLC. A TwinCAT 2 global variable begins with a dot.
	symbolForm = regexp.MustCompile(`^(?:\.` + part + `|` + ident + `(?:` + index + `)*\.` + part + `)(?:\.` + part + `)*$`)
	directForm = regexp.MustCompile(`^(0[xX][0-9A-Fa-f]{1,8}|\d{1,10})/(0[xX][0-9A-Fa-f]{1,8}|\d{1,10})$`)
	lastIndex  = regexp.MustCompile(`^(.*\[(?:-?\d+,)*)(-?\d+)\]$`)
)

type pointKind int

const (
	atSymbol  pointKind = iota // a variable by its name
	atDirect                   // an index group and offset
	atState                    // @state: what the PLC does
	atProgram                  // @program: which program it runs
)

// point is an address, understood.
type point struct {
	kind          pointKind
	name          string // the symbol
	group, offset uint32
	iec           string // the type at an index group and offset
	size          int    // of one value there, in bytes
	count         int
	wire          pb.WireType
}

// iecOf: the type each wire type is read as where there is no symbol to say.
var iecOf = map[pb.WireType]string{
	pb.WireType_BOOL: "BOOL", pb.WireType_INT8: "SINT", pb.WireType_UINT8: "USINT", pb.WireType_INT16: "INT",
	pb.WireType_UINT16: "UINT", pb.WireType_INT32: "DINT", pb.WireType_UINT32: "UDINT", pb.WireType_INT64: "LINT",
	pb.WireType_UINT64: "ULINT", pb.WireType_FLOAT32: "REAL", pb.WireType_FLOAT64: "LREAL",
}

// parse checks an item: its address, and what it is read as there.
func parse(it *pb.Item) (point, error) {
	a := strings.TrimSpace(it.GetAddress())
	p := point{name: a, count: drv.Count(it), wire: it.GetWireType()}
	if p.count > maxCount {
		return p, fmt.Errorf("%d values in one point; at most %d", p.count, maxCount)
	}
	switch strings.ToLower(a) {
	case "@state", "@program":
		p.kind = atState
		if strings.EqualFold(a, "@program") {
			p.kind = atProgram
		}
		if p.count > 1 || !(p.wire == pb.WireType_STRING || p.kind == atState && p.wire == pb.WireType_BOOL) {
			return p, fmt.Errorf("%s is a text", strings.ToLower(a))
		}
		return p, nil
	}
	if m := directForm.FindStringSubmatch(a); m != nil {
		g, gerr := parse32(m[1])
		o, oerr := parse32(m[2])
		if gerr != nil || oerr != nil {
			return p, fmt.Errorf("%q: an index group and an offset are 32-bit numbers", a)
		}
		p.kind, p.group, p.offset = atDirect, uint32(g), uint32(o)
		switch p.wire {
		case pb.WireType_STRING:
			n := int(it.GetStringLength())
			if n == 0 {
				n = 80
			}
			if n > maxText {
				return p, fmt.Errorf("a text of %d characters; at most %d", n, maxText)
			}
			p.iec, p.size = fmt.Sprintf("STRING(%d)", n), n+1
		case pb.WireType_BYTES:
			p.size = 1
		default:
			t, ok := iecOf[p.wire]
			if !ok {
				return p, fmt.Errorf("an index group and offset is not read as %s", strings.ToLower(p.wire.String()))
			}
			p.iec, p.size = t, drv.Size(p.wire)
		}
		return p, nil
	}
	if !symbolForm.MatchString(a) {
		return p, fmt.Errorf("%q is not a variable (MAIN.fSpeed, GVL.stMotor.fCurrent, MAIN.aValues[3]) or an index group and offset (0x4040/8)", it.GetAddress())
	}
	if p.count > 1 && lastIndex.MatchString(a) {
		if _, err := inARow(a, p.count); err != nil {
			return p, err
		}
	}
	return p, nil
}

// parse32 reads a number, decimal or hexadecimal with 0x.
func parse32(s string) (uint64, error) {
	if len(s) > 2 && (s[1] == 'x' || s[1] == 'X') {
		return strconv.ParseUint(s[2:], 16, 32)
	}
	return strconv.ParseUint(s, 10, 32)
}

// inARow names n elements of an array from the one a names: its last index counts up.
func inARow(a string, n int) ([]string, error) {
	m := lastIndex.FindStringSubmatch(a)
	if m == nil {
		return nil, fmt.Errorf("%q names no element of an array", a)
	}
	first, err := strconv.Atoi(m[2])
	if err != nil {
		return nil, err
	}
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d]", m[1], first+i)
	}
	return out, nil
}
