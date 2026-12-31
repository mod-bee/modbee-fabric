// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

//go:embed parameters.tsv
var parametersText string

// parameter is a value the standard gives a number (SPN): the group that carries it and how it lies there.
type parameter struct {
	group, name, unit string
	pgn, spn          uint32
	byte, bit, bits   int // byte and bit counted from 1
	scale, offset     float64
	// field counts from 1 the text of a group of texts, each ended by a "*"; 0: a number.
	field int
}

var allParameters = readParameters(parametersText)

var parameters, parameterOf = indexParameters(allParameters)

// Parameter is one the driver knows by its number.
type Parameter struct {
	Number      uint32
	Name, Group string
	PGN         uint32
	Unit        string
	Wire        pb.WireType
	// States are the words for the values 0, 1, … of one that is not a number; empty: that value has none.
	States []string
}

// Parameters are the ones the driver knows by their number, group by group.
func Parameters() []Parameter {
	out := make([]Parameter, len(allParameters))
	for i, p := range allParameters {
		out[i] = Parameter{Number: p.spn, Name: p.name, Group: p.group, PGN: p.pgn, Unit: p.unit, Wire: p.wire(), States: slices.Clone(states[p.spn])}
	}
	return out
}

func indexParameters(all []*parameter) (map[uint32][]*parameter, map[uint32]*parameter) {
	byGroup, byNumber := map[uint32][]*parameter{}, map[uint32]*parameter{}
	for _, p := range all {
		byGroup[p.pgn] = append(byGroup[p.pgn], p)
		byNumber[p.spn] = p
	}
	return byGroup, byNumber
}

func readParameters(text string) []*parameter {
	var out []*parameter
	for line := range strings.Lines(text) {
		f := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
		if strings.HasPrefix(line, "#") || len(f) != 10 {
			continue
		}
		n := make([]float64, 10)
		for _, i := range []int{1, 2, 4, 5, 6, 7, 8} {
			n[i], _ = strconv.ParseFloat(f[i], 64)
		}
		out = append(out, &parameter{group: f[0], pgn: uint32(n[1]), spn: uint32(n[2]), name: f[3], byte: int(n[4]), bit: int(n[5]), bits: int(n[6]), scale: n[7], offset: n[8], unit: f[9]})
	}
	return append(out,
		&parameter{group: "VI", pgn: 65260, spn: 237, name: "Vehicle identification number", field: 1},
		&parameter{group: "CI", pgn: 65259, spn: 586, name: "Manufacturer", field: 1},
		&parameter{group: "CI", pgn: 65259, spn: 587, name: "Model", field: 2},
		&parameter{group: "CI", pgn: 65259, spn: 588, name: "Serial number", field: 3},
		&parameter{group: "CI", pgn: 65259, spn: 233, name: "Unit number", field: 4},
		&parameter{group: "SOFT", pgn: 65242, spn: 234, name: "Software identification", field: 1},
	)
}

// states are the values that mean something other than a number.
var states = map[uint32][]string{
	899: {"idle, nothing asked", "accelerator pedal", "cruise control", "power takeoff governor", "road speed governor", "traction control",
		"transmission control", "anti-lock braking control", "torque limited", "high speed governor", "braking system", "remote accelerator", "service procedure", "", "other"},
	1675: {"no start asked", "starting, not engaged", "starting, engaged", "start finished", "no start: the engine runs", "no start: preheating",
		"no start: the driveline is engaged", "no start: immobilizer", "no start: the starter is too hot", "no start: the air shutoff valve is active",
		"no start: the emissions control asks for it", "no start: switch the ignition off and on", "no start"},
	3543: {"stopped", "before the start", "starting", "warming up", "running", "cooling down", "stopping", "after the run"},
	695:  {"none", "speed", "torque", "speed and torque limit"},
	696:  {"transient, driveline disengaged", "stable, driveline disengaged", "stable, driveline engaged 1", "stable, driveline engaged 2"},
	897:  {"highest", "high", "medium", "low"},
}

// everyValue: parameters whose highest values mean something too, and not that there is no value.
var everyValue = map[uint32]bool{695: true, 696: true, 897: true}

// ErrNone: the device sends the parameter, and says that it has no value for it or that its sensor has failed.
var (
	ErrNone   = errors.New("the device has no value for it")
	ErrFailed = errors.New("the device says that it is in error")
)

// said reads the values the standard keeps for "no value" (all ones) and "in error" (one less, or its first byte).
func said(raw uint64, bits int) error {
	switch top := raw >> max(bits-8, 0); {
	case bits == 1:
		return nil
	case raw == 1<<bits-1, bits >= 8 && top == 0xFF:
		return ErrNone
	case bits < 8 && bits > 1 && bits != 3 && raw == 1<<bits-2, bits >= 8 && top == 0xFE:
		return ErrFailed
	case bits >= 8 && top > 0xFA:
		return ErrNone
	}
	return nil
}

// most is the highest raw value that is a value.
func most(bits int) uint64 {
	if bits < 8 {
		return 1<<bits - 1
	}
	return 0xFB<<(bits-8) - 1
}

// bitsAt reads up to 64 bits, the lowest first; byte and bit are counted from 1.
func bitsAt(data []byte, byte1, bit1, bits int) (uint64, error) {
	from := (byte1-1)*8 + bit1 - 1
	if from+bits > len(data)*8 {
		return 0, fmt.Errorf("the message carries %d bytes", len(data))
	}
	var v uint64
	for i := range bits {
		at := from + i
		v |= uint64(data[at/8]>>(at%8)&1) << i
	}
	return v, nil
}

func setBits(data []byte, byte1, bit1, bits int, v uint64) {
	from := (byte1-1)*8 + bit1 - 1
	for i := range bits {
		at := from + i
		data[at/8] = data[at/8]&^(1<<(at%8)) | byte(v>>i&1)<<(at%8)
	}
}

// raw takes a number's bits out of its group.
func (p *parameter) raw(data []byte) (uint64, error) {
	v, err := bitsAt(data, p.byte, p.bit, p.bits)
	if err != nil {
		return 0, err
	}
	if !everyValue[p.spn] {
		err = said(v, p.bits)
	}
	return v, err
}

func (p *parameter) whole() bool {
	return p.scale == math.Trunc(p.scale) && p.offset == math.Trunc(p.offset)
}

// wire is what the parameter reads as by itself.
func (p *parameter) wire() pb.WireType {
	switch {
	case p.field > 0:
		return pb.WireType_STRING
	case p.bits == 2 && !everyValue[p.spn]:
		return pb.WireType_BOOL
	case !p.whole():
		return pb.WireType_FLOAT64
	case p.offset < 0:
		return pb.WireType_INT64
	}
	return pb.WireType_UINT64
}

// take is the parameter's value as a wire type reads it.
func (p *parameter) take(w pb.WireType, data []byte) (any, error) {
	if p.field > 0 {
		return p.text(data)
	}
	raw, err := p.raw(data)
	if err != nil {
		return nil, err
	}
	return shape(w, float64(raw)*p.scale+p.offset, raw, states[p.spn])
}

// text is one of a group's texts.
func (p *parameter) text(data []byte) (any, error) {
	if p.spn == 234 && len(data) > 0 {
		data = data[1:] // the count of its texts
	}
	texts := strings.Split(clean(data), "*")
	if p.spn == 234 {
		var said []string
		for _, t := range texts {
			if t = strings.TrimSpace(t); t != "" {
				said = append(said, t)
			}
		}
		texts = []string{strings.Join(said, ", ")}
	}
	if p.field > len(texts) || strings.TrimSpace(texts[p.field-1]) == "" {
		return nil, ErrNone
	}
	return strings.TrimSpace(texts[p.field-1]), nil
}

// clean is a message's text, without what fills it up.
func clean(data []byte) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return -1
		}
		return r
	}, string(latin(data)))
}

func latin(data []byte) []rune {
	out := make([]rune, len(data))
	for i, b := range data {
		out[i] = rune(b)
	}
	return out
}

// shape gives a number the form a wire type wants.
func shape(w pb.WireType, v float64, raw uint64, texts []string) (any, error) {
	switch w {
	case pb.WireType_BOOL:
		return raw != 0, nil
	case pb.WireType_STRING:
		if raw < uint64(len(texts)) && texts[raw] != "" {
			return texts[raw], nil
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return v, nil
	}
	low, high := limits(w)
	if v = math.Round(v); v < low || v > high {
		return nil, fmt.Errorf("%v does not fit a %s", v, strings.ToLower(w.String()))
	}
	if low < 0 {
		return int64(v), nil
	}
	return uint64(v), nil
}

func limits(w pb.WireType) (low, high float64) {
	switch w {
	case pb.WireType_INT8:
		return math.MinInt8, math.MaxInt8
	case pb.WireType_INT16:
		return math.MinInt16, math.MaxInt16
	case pb.WireType_INT32:
		return math.MinInt32, math.MaxInt32
	case pb.WireType_INT64:
		return math.MinInt64, 1<<63 - 1024
	case pb.WireType_UINT8:
		return 0, math.MaxUint8
	case pb.WireType_UINT16:
		return 0, math.MaxUint16
	case pb.WireType_UINT32:
		return 0, math.MaxUint32
	}
	return 0, 1<<64 - 2048
}

// number reads a value somebody writes; a text may be one of texts.
func number(v any, texts []string) (float64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case float32:
		return float64(x), nil
	case float64:
		return x, nil
	case string:
		for i, t := range texts {
			if t != "" && strings.EqualFold(t, strings.TrimSpace(x)) {
				return float64(i), nil
			}
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f, nil
		}
		return 0, fmt.Errorf("%q is not a number", x)
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

// lay puts a value into a group's bytes.
func (p *parameter) lay(data []byte, v any) error {
	if p.field > 0 {
		return fmt.Errorf("%s is read, not written", p.name)
	}
	f, err := number(v, states[p.spn])
	if err != nil {
		return err
	}
	if _, isText := v.(string); isText && states[p.spn] != nil {
		f = f*p.scale + p.offset
	}
	if low, high := p.offset, float64(most(p.bits))*p.scale+p.offset; math.IsNaN(f) || f < low || f > high {
		return fmt.Errorf("%s is %v to %v, not %v", p.name, low, high, f)
	}
	setBits(data, p.byte, p.bit, p.bits, uint64(math.Round((f-p.offset)/p.scale)))
	return nil
}

// length is how many bytes a group has: as far as its parameters reach, and never less than a frame.
func length(pgn uint32) int {
	n := 8
	for _, p := range parameters[pgn] {
		n = max(n, p.byte-1+(p.bit-1+p.bits+7)/8)
	}
	return n
}

// Fault is one a device reports: the parameter it is about, what is wrong with it, and how often it was.
type Fault struct {
	SPN   uint32
	FMI   uint8
	Count uint8 // 127: not known
}

// failures say what is wrong, by the failure mode's number (FMI).
var failures = [32]string{
	0: "above normal, most severe", 1: "below normal, most severe", 2: "erratic or incorrect data", 3: "voltage above normal or shorted high",
	4: "voltage below normal or shorted low", 5: "current below normal or open circuit", 6: "current above normal or shorted to ground",
	7: "mechanical system not responding", 8: "abnormal frequency or pulse", 9: "abnormal update rate", 10: "abnormal rate of change",
	11: "cause not known", 12: "bad device or component", 13: "out of calibration", 14: "special instructions",
	15: "above normal, least severe", 16: "above normal, moderately severe", 17: "below normal, least severe", 18: "below normal, moderately severe",
	19: "received network data in error", 20: "drifted high", 21: "drifted low", 31: "condition exists",
}

func (f Fault) String() string {
	name := fmt.Sprintf("SPN %d", f.SPN)
	if p := parameterOf[f.SPN]; p != nil {
		name = fmt.Sprintf("%s (SPN %d)", p.name, f.SPN)
	}
	what := failures[f.FMI&31]
	if what == "" {
		what = "failure"
	}
	s := fmt.Sprintf("%s: %s (FMI %d)", name, what, f.FMI)
	if f.Count > 1 && f.Count < 127 {
		s += fmt.Sprintf(", %d times", f.Count)
	}
	return s
}

// ReadFaults reads the faults of a diagnostic message (DM1, DM2): after two bytes for the lamps, four for each fault.
func ReadFaults(data []byte) ([]Fault, error) {
	if len(data) < 2 {
		return nil, fmt.Errorf("the message carries %d bytes", len(data))
	}
	out := []Fault{}
	for b := data[2:]; len(b) >= 4; b = b[4:] {
		if v := binary.LittleEndian.Uint32(b); v == 0 || v == math.MaxUint32 {
			continue // none
		}
		out = append(out, Fault{SPN: uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2]>>5)<<16, FMI: b[2] & 31, Count: b[3] & 0x7F})
	}
	return out, nil
}

// AppendFaults lays faults behind a diagnostic message's two lamp bytes.
func AppendFaults(b []byte, faults []Fault) []byte {
	if len(faults) == 0 {
		return append(b, 0, 0, 0, 0, 0xFF, 0xFF)
	}
	for _, f := range faults {
		b = append(b, byte(f.SPN), byte(f.SPN>>8), byte(f.SPN>>16)<<5|f.FMI&31, f.Count&0x7F)
	}
	for len(b) < 8 {
		b = append(b, 0xFF)
	}
	return b
}

// lamps are the lamps of a diagnostic message: the bit, counted from 1, each begins at in its first byte.
var lamps = map[string]int{"protect": 1, "warning": 3, "stop": 5, "malfunction": 7}
