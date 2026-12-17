// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package modbusserver is the gateway's northbound Modbus server: the gateway answers as a
// Modbus TCP server (a slave) so a PLC, an HMI or a SCADA reads — and, where the map allows, writes — the gateway's
// tags
// as Modbus registers. The register map (tag → table, address, wire type, word order, writable) is core's; the values
// are core's live values; a write goes through core's one write path. otfabric's go-modbus server parses and answers
// the frames; this package is the register store behind it.
package modbusserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
)

// The four Modbus tables, and the files (functions 20 and 21) and FIFO queues (function 24) beside them.
const (
	Coil          = "coil"
	DiscreteInput = "discrete-input"
	InputRegister = "input-register"
	HoldingReg    = "holding-register"
	// FileRecord is a file's records: Point.File the file number (1–65535), Point.Address the first record (0–9999).
	FileRecord = "file-record"
	// FIFO is a FIFO queue at its pointer address (1-based, as registers): the tag holds a list of at most 31 values.
	FIFO = "fifo"
)

// maxFIFO is the most values a FIFO queue answers (the Modbus specification's).
const maxFIFO = 31

// Point is one tag on the wire: its table, its 1-based address (as people and the gateway's Modbus driver number them;
// the wire carries address-1), how it is encoded and whether a client may write it.
type Point struct {
	TagID     string `json:"tagId"`
	Path      string `json:"path"`
	DataType  string `json:"dataType"` // the tag's: bool | int | float
	Table     string `json:"table"`
	Address   int    `json:"address"`
	WireType  string `json:"wireType"`  // bool | int16 | uint16 | int32 | uint32 | float32 | int64 | float64
	WordOrder string `json:"wordOrder"` // big (high word first, the Modbus habit) | little
	Writable  bool   `json:"writable"`
	// File is the file number of a file-record point (1–65535).
	File int `json:"file,omitempty"`
}

// Config is what the server answers: the unit ids, who may connect and the register map. Version changes with every
// change core saves.
type Config struct {
	Version  int      `json:"version"`
	UnitIDs  []int    `json:"unitIds"`
	Allow    []string `json:"allow"` // addresses or networks (10.0.0.5, 10.0.0.0/24); empty: anyone
	Points   []Point  `json:"points"`
	Identity Identity `json:"identity"`
	// SunSpec is the gateway as a SunSpec device on a unit id of its own (nil: none).
	SunSpec *SunSpec `json:"sunspec"`
}

// Words a wire type takes in a register table.
func words(wire string) int {
	switch wire {
	case "bool", "int16", "uint16":
		return 1
	case "int32", "uint32", "float32":
		return 2
	case "int64", "float64":
		return 4
	}
	return 0
}

func bitTable(t string) bool { return t == Coil || t == DiscreteInput }

// span is how many addresses a point takes in its table.
func (p Point) span() int {
	if bitTable(p.Table) {
		return 1
	}
	return words(p.WireType)
}

// slot is one address of a table: the point there and which of its words.
type slot struct {
	p    *Point
	word int
}

// compiled is a config ready to answer: each table's addresses (0-based, as on the wire) to their slots.
type compiled struct {
	version  int
	identity Identity
	units    map[int]bool
	allow    []*net.IPNet
	tables   map[string]map[int]slot
	// files are each file's records (file number → record number → slot); fifos each queue's pointer address
	// (0-based, as on the wire) → its point.
	files map[int]map[int]slot
	fifos map[int]*Point
	ss    *ssCompiled
}

func compile(c Config) (*compiled, error) {
	out := &compiled{version: c.Version, identity: c.Identity, units: map[int]bool{}, tables: map[string]map[int]slot{},
		files: map[int]map[int]slot{}, fifos: map[int]*Point{}}
	for _, u := range c.UnitIDs {
		if u < 0 || u > 255 {
			return nil, fmt.Errorf("unit id %d is not 0–255", u)
		}
		out.units[u] = true
	}
	if c.SunSpec != nil {
		ss, err := compileSunSpec(c.SunSpec)
		if err != nil {
			return nil, err
		}
		if out.units[ss.cfg.UnitID] {
			return nil, fmt.Errorf("SunSpec: unit id %d is the register map's too", ss.cfg.UnitID)
		}
		out.ss = ss
	}
	for _, a := range c.Allow {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !strings.Contains(a, "/") {
			if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
				a += "/32"
			} else {
				a += "/128"
			}
		}
		_, n, err := net.ParseCIDR(a)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address or a network", a)
		}
		out.allow = append(out.allow, n)
	}
	for i := range c.Points {
		p := &c.Points[i]
		switch p.Table {
		case Coil, DiscreteInput, InputRegister, HoldingReg:
		case FileRecord:
			if err := out.addRecord(p); err != nil {
				return nil, err
			}
			continue
		case FIFO:
			if err := out.addFIFO(p); err != nil {
				return nil, err
			}
			continue
		default:
			return nil, fmt.Errorf("%s: %q is not a Modbus table", p.Path, p.Table)
		}
		if bitTable(p.Table) && p.WireType != "bool" {
			return nil, fmt.Errorf("%s: a %s holds one bit (bool)", p.Path, p.Table)
		}
		if words(p.WireType) == 0 {
			return nil, fmt.Errorf("%s: %q is not a wire type the server encodes", p.Path, p.WireType)
		}
		if p.Writable && (p.Table == DiscreteInput || p.Table == InputRegister) {
			return nil, fmt.Errorf("%s: a %s is read-only on the wire", p.Path, p.Table)
		}
		n := p.span()
		if p.Address < 1 || p.Address+n-1 > 65536 {
			return nil, fmt.Errorf("%s: %s %d is out of 1–65536", p.Path, p.Table, p.Address)
		}
		t := out.tables[p.Table]
		if t == nil {
			t = map[int]slot{}
			out.tables[p.Table] = t
		}
		for w := 0; w < n; w++ {
			at := p.Address - 1 + w
			if o, taken := t[at]; taken {
				return nil, fmt.Errorf("%s and %s overlap at %s %d", o.p.Path, p.Path, p.Table, at+1)
			}
			t[at] = slot{p: p, word: w}
		}
	}
	return out, nil
}

// addRecord places a file-record point in its file.
func (c *compiled) addRecord(p *Point) error {
	n := words(p.WireType)
	switch {
	case p.File < 1 || p.File > 0xFFFF:
		return fmt.Errorf("%s: file %d is out of 1–65535", p.Path, p.File)
	case n == 0:
		return fmt.Errorf("%s: %q is not a wire type the server encodes", p.Path, p.WireType)
	case p.Address < 0 || p.Address+n-1 > 9999:
		return fmt.Errorf("%s: record %d of file %d is out of 0–9999", p.Path, p.Address, p.File)
	}
	f := c.files[p.File]
	if f == nil {
		f = map[int]slot{}
		c.files[p.File] = f
	}
	for w := 0; w < n; w++ {
		if o, taken := f[p.Address+w]; taken {
			return fmt.Errorf("%s and %s overlap at record %d of file %d", o.p.Path, p.Path, p.Address+w, p.File)
		}
		f[p.Address+w] = slot{p: p, word: w}
	}
	return nil
}

// addFIFO places a FIFO queue at its pointer address.
func (c *compiled) addFIFO(p *Point) error {
	switch {
	case p.WireType != "int16" && p.WireType != "uint16":
		return fmt.Errorf("%s: a FIFO queue holds one register per value (int16 or uint16)", p.Path)
	case p.Writable:
		return fmt.Errorf("%s: a FIFO queue is read only (function 24)", p.Path)
	case p.Address < 1 || p.Address > 65536:
		return fmt.Errorf("%s: FIFO pointer address %d is out of 1–65536", p.Path, p.Address)
	}
	if o := c.fifos[p.Address-1]; o != nil {
		return fmt.Errorf("%s and %s are both the FIFO queue at %d", o.Path, p.Path, p.Address)
	}
	c.fifos[p.Address-1] = p
	return nil
}

// allowed is whether a client's address may connect.
func (c *compiled) allowed(addr net.Addr) bool {
	if len(c.allow) == 0 {
		return true
	}
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	for _, n := range c.allow {
		if n.Contains(ta.IP) {
			return true
		}
	}
	return false
}

// ── values ↔ registers ─────────────────────────────────────────────────────────────────────────────────────────────

var errRange = errors.New("does not fit")

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

// bit is a value as one coil or discrete input.
func bit(v any) (bool, error) {
	if b, ok := v.(bool); ok {
		return b, nil
	}
	if f, ok := num(v); ok {
		return f != 0, nil
	}
	return false, fmt.Errorf("%v is not on/off", v)
}

// encode is a value as the registers of its wire type, in the point's word order (each register big-endian).
func encode(p *Point, v any) ([]uint16, error) {
	f, ok := num(v)
	if !ok {
		return nil, fmt.Errorf("%v is not a number", v)
	}
	b := make([]byte, 8)
	n := words(p.WireType)
	integer := func(lo, hi float64) (float64, error) {
		r := math.Round(f)
		if math.IsNaN(f) || r < lo || r > hi {
			return 0, fmt.Errorf("%s: %v %w %s", p.Path, v, errRange, p.WireType)
		}
		return r, nil
	}
	switch p.WireType {
	case "bool":
		if f != 0 {
			binary.BigEndian.PutUint16(b, 1)
		}
	case "int16":
		r, err := integer(math.MinInt16, math.MaxInt16)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint16(b, uint16(int16(r)))
	case "uint16":
		r, err := integer(0, math.MaxUint16)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint16(b, uint16(r))
	case "int32":
		r, err := integer(math.MinInt32, math.MaxInt32)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint32(b, uint32(int32(r)))
	case "uint32":
		r, err := integer(0, math.MaxUint32)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint32(b, uint32(r))
	case "float32":
		if math.Abs(f) > math.MaxFloat32 && !math.IsInf(f, 0) {
			return nil, fmt.Errorf("%s: %v %w float32", p.Path, v, errRange)
		}
		binary.BigEndian.PutUint32(b, math.Float32bits(float32(f)))
	case "int64":
		r, err := integer(math.MinInt64, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint64(b, uint64(int64(r)))
	case "float64":
		binary.BigEndian.PutUint64(b, math.Float64bits(f))
	}
	regs := make([]uint16, n)
	for i := range regs {
		regs[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	if p.WordOrder == "little" {
		for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
			regs[i], regs[j] = regs[j], regs[i]
		}
	}
	return regs, nil
}

// decode is the value a client wrote in a point's registers, as the tag takes it (bool, an integer, a number).
func decode(p *Point, regs []uint16) (any, error) {
	n := words(p.WireType)
	if len(regs) != n {
		return nil, fmt.Errorf("%s takes %d registers", p.Path, n)
	}
	r := append([]uint16(nil), regs...)
	if p.WordOrder == "little" {
		for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
			r[i], r[j] = r[j], r[i]
		}
	}
	b := make([]byte, 2*n)
	for i, x := range r {
		binary.BigEndian.PutUint16(b[2*i:], x)
	}
	var f float64
	integer := true
	switch p.WireType {
	case "bool":
		return asTag(p, float64(binary.BigEndian.Uint16(b)), true), nil
	case "int16":
		f = float64(int16(binary.BigEndian.Uint16(b)))
	case "uint16":
		f = float64(binary.BigEndian.Uint16(b))
	case "int32":
		f = float64(int32(binary.BigEndian.Uint32(b)))
	case "uint32":
		f = float64(binary.BigEndian.Uint32(b))
	case "float32":
		f, integer = float64(math.Float32frombits(binary.BigEndian.Uint32(b))), false
	case "int64":
		f = float64(int64(binary.BigEndian.Uint64(b)))
	case "float64":
		f, integer = math.Float64frombits(binary.BigEndian.Uint64(b)), false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%s: not a number", p.Path)
	}
	return asTag(p, f, integer), nil
}

// asTag is a number as the tag's data type takes it: a bool tag on/off, an int tag a whole number.
func asTag(p *Point, f float64, integer bool) any {
	switch p.DataType {
	case "bool":
		return f != 0
	case "int":
		if !integer {
			return math.Round(f)
		}
	}
	return f
}
