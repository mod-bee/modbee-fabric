// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/otfabric/go-s7comm/model"
	"github.com/otfabric/go-s7comm/wire"
)

// Address: an area ("DB12", "M", "I", "Q", "P", "T", "C"), a byte offset (a timer's or counter's number on T and C)
// and an optional bit (-1 = none); or one of the CPU's own points (System: "CPU:STATE", "BLOCK:DB1").
type Address struct {
	Area   string
	Offset int
	Bit    int
	// Output: a peripheral output (%PQW), which the gateway writes; a peripheral input (%PIW) is read only.
	Output bool
	// Logo: written as a LOGO! VM address (%VW10, %V10.3): data block 1.
	Logo   bool
	System string
}

var (
	dbForm     = regexp.MustCompile(`^%DB(\d{1,5})\.DB([XBWD])(\d{1,7})(?:\.([0-7]))?$`)
	areaForm   = regexp.MustCompile(`^%([MIQEA])([XBWD]?)(\d{1,7})(?:\.([0-7]))?$`)
	logoForm   = regexp.MustCompile(`^%V([XBWD]?)(\d{1,7})(?:\.([0-7]))?$`)
	periphForm = regexp.MustCompile(`^%P([IEQA])([BWD])(\d{1,7})$`)
	elemForm   = regexp.MustCompile(`^%([TCZ])(\d{1,5})$`)
	cpuForm    = regexp.MustCompile(`^CPU:(STATE|PROTECTION|IDENTITY|DIAGNOSTICS|BLOCKS|PROGRAM)$`)
	blockForm  = regexp.MustCompile(`^BLOCK:(OB|DB|SDB|FC|SFC|FB|SFB)(\d{1,5})(:BODY)?$`)
)

// blockTypes: the block types a BLOCK point names.
var blockTypes = map[string]model.BlockType{
	"OB": model.BlockOB, "DB": model.BlockDB, "SDB": model.BlockSDB, "FC": model.BlockFC, "SFC": model.BlockSFC,
	"FB": model.BlockFB, "SFB": model.BlockSFB,
}

// ParseAddress reads %DB1.DBW20, %DB1.DBX0.3, %MW10, %M0.1, %I0.0, %Q1.2 (E/A are the German I/Q), the peripheral
// %PIW256 / %PQW256 (PE/PA), timers %T5 and counters %C3 (Z), a LOGO!'s VM %VW10 / %V10.3, and the CPU's own points
// CPU:STATE, CPU:PROTECTION, CPU:IDENTITY, CPU:DIAGNOSTICS, CPU:BLOCKS, CPU:PROGRAM, BLOCK:DB1 and BLOCK:DB1:BODY.
func ParseAddress(s string) (Address, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if cpuForm.MatchString(s) {
		return Address{System: s, Bit: -1}, nil
	}
	if m := blockForm.FindStringSubmatch(s); m != nil {
		if n, _ := strconv.Atoi(m[2]); n == 0 && (m[1] == "OB" || m[1] == "DB" || m[1] == "FC" || m[1] == "FB") { // SDB 0, SFC 0 and SFB 0 exist
			return Address{}, fmt.Errorf("%s: block 0 does not exist", s)
		}
		n, _ := strconv.Atoi(m[2])
		return Address{System: "BLOCK:" + m[1] + strconv.Itoa(n) + m[3], Bit: -1}, nil
	}
	if m := periphForm.FindStringSubmatch(s); m != nil {
		o, _ := strconv.Atoi(m[3])
		return Address{Area: "P", Offset: o, Bit: -1, Output: m[1] == "Q" || m[1] == "A"}, nil
	}
	if m := elemForm.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[2])
		if n > 65535 {
			return Address{}, fmt.Errorf("%s: timers and counters are numbered 0 to 65535", s)
		}
		return Address{Area: map[string]string{"T": "T", "C": "C", "Z": "C"}[m[1]], Offset: n, Bit: -1}, nil
	}
	var area, size, off, bit string
	logo := false
	if m := dbForm.FindStringSubmatch(s); m != nil {
		area, size, off, bit = "DB"+strings.TrimLeft(m[1], "0"), m[2], m[3], m[4]
		if area == "DB" {
			return Address{}, fmt.Errorf("%s: data block 0 does not exist", s)
		}
	} else if m := areaForm.FindStringSubmatch(s); m != nil {
		area, size, off, bit = map[string]string{"M": "M", "I": "I", "E": "I", "Q": "Q", "A": "Q"}[m[1]], m[2], m[3], m[4]
	} else if m := logoForm.FindStringSubmatch(s); m != nil {
		area, size, off, bit, logo = "DB1", m[1], m[2], m[3], true
	} else {
		return Address{}, fmt.Errorf("%q is not an S7 address (e.g. %%DB1.DBW20, %%DB1.DBX0.3, %%MW10, %%I0.0, %%PIW256, %%T5, %%VW10, CPU:STATE)", s)
	}
	o, _ := strconv.Atoi(off)
	a := Address{Area: area, Offset: o, Bit: -1, Logo: logo}
	if bit != "" {
		a.Bit, _ = strconv.Atoi(bit)
	}
	if size == "X" && a.Bit < 0 {
		return Address{}, fmt.Errorf("%s: a bit address needs its bit (.0 to .7)", s)
	}
	if size != "" && size != "X" && a.Bit >= 0 {
		return Address{}, fmt.Errorf("%s: only a bit (X) address has a bit number", s)
	}
	return a, nil
}

func (a Address) prefix() string {
	switch {
	case a.Logo:
		return "%V"
	case strings.HasPrefix(a.Area, "DB"):
		return "%" + a.Area + ".DB"
	case a.Area == "P" && a.Output:
		return "%PQ"
	case a.Area == "P":
		return "%PI"
	}
	return "%" + a.Area
}

func (a Address) String() string {
	switch {
	case a.System != "":
		return a.System
	case a.Area == "T" || a.Area == "C":
		return fmt.Sprintf("%%%s%d", a.Area, a.Offset)
	case a.Bit >= 0 && strings.HasPrefix(a.Area, "DB") && !a.Logo:
		return fmt.Sprintf("%sX%d.%d", a.prefix(), a.Offset, a.Bit)
	case a.Bit >= 0:
		return fmt.Sprintf("%s%d.%d", a.prefix(), a.Offset, a.Bit)
	}
	return fmt.Sprintf("%sB%d", a.prefix(), a.Offset)
}

// elements: whether the area is addressed by element (timers, counters), two bytes each.
func (a Address) elements() bool { return a.Area == "T" || a.Area == "C" }

// area is where an area's bytes are read and written: a data block by number, merkers, inputs, outputs, the
// peripheral I/O, timers and counters (first and n in elements there).
func area(name string, first, n int) model.Address {
	switch name {
	case "M":
		return model.Address{Area: model.AreaMerkers, Start: first, Size: n}
	case "I":
		return model.Address{Area: model.AreaInputs, Start: first, Size: n}
	case "Q":
		return model.Address{Area: model.AreaOutputs, Start: first, Size: n}
	case "P":
		return model.Address{Area: model.Area(wire.AreaPeripheral), Start: first, Size: n}
	case "T":
		return model.Address{Area: model.AreaTimer, Start: first, Size: n}
	case "C":
		return model.Address{Area: model.AreaCounter, Start: first, Size: n}
	}
	db, _ := strconv.Atoi(strings.TrimPrefix(name, "DB"))
	return model.Address{Area: model.AreaDB, DBNumber: db, Start: first, Size: n}
}
