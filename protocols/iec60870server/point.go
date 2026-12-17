// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec60870server is the controlled station of IEC 60870-5-104 and -101 as the gateway serves it (northbound,
// on otfabric's go-iec60870-5): the tags of core's point map as information objects, answered to station, group and
// counter interrogation and read commands, reported spontaneously on change (deadbands, time tags), and commanded
// through core's one write path (single, double, regulating step, set point, bitstring; direct or selected first),
// with the system commands (clock synchronisation, test, reset process, delay acquisition, parameters). The two
// standards differ only in how the ASDUs travel: a Peer answers the controlling station that asked, a Line carries
// the station's own reports (iec104server: TCP sessions and redundancy groups; iec101server: a serial line, class 1
// and class 2 data). The serial lines of the IEC 101, 102 and 103 servers are opened here too (Serve).
package iec60870server

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// The monitor types a point is sent as (with a CP56Time2a time tag, or IEC 101's CP24Time2a one).
const (
	TypeSingle     = "single"     // M_SP_NA_1 / M_SP_TB_1 (M_SP_TA_1)
	TypeDouble     = "double"     // M_DP_NA_1 / M_DP_TB_1 (M_DP_TA_1)
	TypeStep       = "step"       // M_ST_NA_1 / M_ST_TB_1 (M_ST_TA_1)
	TypeBitstring  = "bitstring"  // M_BO_NA_1 / M_BO_TB_1 (M_BO_TA_1)
	TypeNormalized = "normalized" // M_ME_NA_1 / M_ME_TD_1 (M_ME_TA_1)
	TypeScaled     = "scaled"     // M_ME_NB_1 / M_ME_TE_1 (M_ME_TB_1)
	TypeFloat      = "float"      // M_ME_NC_1 / M_ME_TF_1 (M_ME_TC_1)
	TypeTotal      = "total"      // M_IT_NA_1 / M_IT_TB_1 (M_IT_TA_1)
)

// carries are the tag types each monitor type carries (core checks the same).
var carries = map[string][]string{
	TypeSingle: {"bool", "int"}, TypeDouble: {"bool", "int"}, TypeStep: {"int"}, TypeBitstring: {"int"},
	TypeNormalized: {"float"}, TypeScaled: {"int", "float"}, TypeFloat: {"float", "int"}, TypeTotal: {"int"},
}

// measured are the types a deadband applies to.
var measured = map[string]bool{TypeNormalized: true, TypeScaled: true, TypeFloat: true, TypeStep: true, TypeTotal: true}

// Point is one row of the map as core serves it: a tag as one information object.
type Point struct {
	TagID         string  `json:"tagId"`
	Path          string  `json:"path"`
	DataType      string  `json:"dataType"`
	CommonAddress int     `json:"commonAddress"`
	IOA           int     `json:"ioa"`
	Type          string  `json:"type"`
	TimeTag       bool    `json:"timeTag"`
	Group         int     `json:"group"`
	Deadband      float64 `json:"deadband"`
	Writable      bool    `json:"writable"`
	CommandIOA    int     `json:"commandIoa"`
	Select        bool    `json:"select"`
}

func (p Point) commandIOA() int {
	if p.CommandIOA > 0 {
		return p.CommandIOA
	}
	return p.IOA
}

// Limits are the addresses the fields of a profile carry: the largest common address that is not the broadcast one,
// and the largest object address.
type Limits struct {
	MaxCommonAddr int
	MaxIOA        int
}

// LimitsOf are the limits of an ASDU layout.
func LimitsOf(p asdu.Params) Limits {
	l := Limits{MaxCommonAddr: 65534, MaxIOA: 16777215}
	if p.CommonAddrSize == 1 {
		l.MaxCommonAddr = 254
	}
	switch p.IOASize {
	case 1:
		l.MaxIOA = 255
	case 2:
		l.MaxIOA = 65535
	}
	return l
}

// CheckPoints is why a map cannot be served (the rules core checks, again), or nil.
func CheckPoints(points []Point, l Limits) error {
	objects := map[[2]int]string{}
	commands := map[[2]int]string{}
	for _, p := range points {
		if !contains(carries[p.Type], p.DataType) {
			return fmt.Errorf("%s: a %s point does not carry a %s tag", p.Path, p.Type, p.DataType)
		}
		if p.CommonAddress < 1 || p.CommonAddress > l.MaxCommonAddr || p.IOA < 1 || p.IOA > l.MaxIOA || p.CommandIOA < 0 || p.CommandIOA > l.MaxIOA {
			return fmt.Errorf("%s: %d/%d is not a point's address (common address 1-%d, object address 1-%d)", p.Path, p.CommonAddress, p.IOA, l.MaxCommonAddr, l.MaxIOA)
		}
		if p.Deadband < 0 || (p.Deadband > 0 && !measured[p.Type]) {
			return fmt.Errorf("%s: a %s point takes no deadband", p.Path, p.Type)
		}
		if p.Writable && p.Type == TypeTotal {
			return fmt.Errorf("%s: an integrated total has no command", p.Path)
		}
		at := [2]int{p.CommonAddress, p.IOA}
		if o, ok := objects[at]; ok {
			return fmt.Errorf("%s clashes with %s at %d/%d", p.Path, o, p.CommonAddress, p.IOA)
		}
		objects[at] = p.Path
		if p.Writable {
			cmd := [2]int{p.CommonAddress, p.commandIOA()}
			if o, ok := commands[cmd]; ok {
				return fmt.Errorf("%s: its command clashes with %s's at %d/%d", p.Path, o, cmd[0], cmd[1])
			}
			commands[cmd] = p.Path
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// value is a tag's live value as core gave it: the value, its quality (192 Good) and when it was read (Unix ms).
type value struct {
	v any
	q int
	t int64
}

// quality is the gateway's quality as IEC 104's quality descriptor: Good is good; a value the gateway holds from
// before (last known, stale, uncertain) is not topical; a device not connected is invalid and not topical; anything
// else bad is invalid. A server that lost core's values marks every point not topical.
func quality(q int, stale bool) asdu.Quality {
	var out asdu.Quality
	switch {
	case q == drv.QualityGood || q == 2:
	case q == drv.QualityNotConnected:
		out = asdu.QualityInvalid | asdu.QualityNotTopical
	case q == drv.QualityLastKnown || q == drv.QualityStale || (q >= 64 && q < 192):
		out = asdu.QualityNotTopical
	default:
		out = asdu.QualityInvalid
	}
	if stale {
		out |= asdu.QualityNotTopical
	}
	return out
}

// number is a value as a number (a bool 0 or 1); ok is false for none.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x)
	case float32:
		return float64(x), true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case uint64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint32:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// point is a row of the map as the server serves it, with what it last reported and what the controlling stations
// set at run time (a threshold parameter, a counter's frozen value).
type point struct {
	Point
	ca  asdu.CommonAddr
	ioa asdu.IOA
	cmd asdu.IOA
	// sent is the value and quality last reported spontaneously (or the baseline a change is measured from).
	sent    *reported
	param   float64 // a threshold a controlling station loaded (P_ME_*); 0: the map's deadband
	frozen  *value  // a counter frozen by a counter interrogation
	counter uint8   // a counter's sequence number (0..31), counted at each freeze
}

type reported struct {
	n  float64
	ok bool
	q  asdu.Quality
}

// key names a point across config versions: its runtime state carries over while its tag, address and type stay.
func (p *point) key() string {
	return fmt.Sprintf("%s|%d/%d|%s", p.TagID, p.CommonAddress, p.IOA, p.Type)
}

func (p *point) deadband() float64 {
	if p.param > 0 {
		return p.param
	}
	return p.Deadband
}

// overflow names a value outside what the type carries.
const overflow = asdu.QualityOverflow

// object is the point's information object of a value: with its quality, a time tag when at is not zero.
func (p *point) object(v value, stale bool, at time.Time) asdu.InformationObject {
	q := quality(v.q, stale)
	n, ok := number(v.v)
	if !ok {
		q |= asdu.QualityInvalid
	}
	var ts asdu.Timestamp
	if !at.IsZero() {
		ts = asdu.At(at)
	}
	switch p.Type {
	case TypeSingle:
		return asdu.SinglePoint{IOA: p.ioa, Value: n != 0, Quality: q &^ overflow, Time: ts}
	case TypeDouble:
		state := asdu.DoubleIndeterminate
		switch {
		case p.DataType == "bool" && n != 0:
			state = asdu.DoubleOn
		case p.DataType == "bool":
			state = asdu.DoubleOff
		case n >= 0 && n <= 3 && n == math.Trunc(n):
			state = asdu.DoubleState(n)
		default:
			q |= asdu.QualityInvalid
		}
		return asdu.DoublePoint{IOA: p.ioa, Value: state, Quality: q &^ overflow, Time: ts}
	case TypeStep:
		r, of := clamp(math.Round(n), -64, 63)
		if of {
			q |= overflow
		}
		return asdu.StepPosition{IOA: p.ioa, Value: int8(r), Quality: q, Time: ts}
	case TypeBitstring:
		if n < 0 || n > math.MaxUint32 || n != math.Trunc(n) {
			q |= asdu.QualityInvalid
			n = 0
		}
		return asdu.Bitstring32{IOA: p.ioa, Value: uint32(n), Quality: q &^ overflow, Time: ts}
	case TypeNormalized:
		if n < -1 || n > 1-1.0/32768 {
			q |= overflow
		}
		return asdu.MeasuredNormalized{IOA: p.ioa, Value: asdu.NormalizedFromFloat(n), Quality: q, Time: ts}
	case TypeScaled:
		r, of := clamp(math.Round(n), math.MinInt16, math.MaxInt16)
		if of {
			q |= overflow
		}
		return asdu.MeasuredScaled{IOA: p.ioa, Value: int16(r), Quality: q, Time: ts}
	case TypeTotal:
		// A counter past 32 bits carries over: its low 32 bits, the carry flagged.
		w := int64(math.Round(n))
		return asdu.IntegratedTotal{IOA: p.ioa, Value: int32(uint32(w)), Sequence: p.counter, Carry: w > math.MaxInt32 || w < math.MinInt32,
			Invalid: q&asdu.QualityInvalid != 0, Time: ts}
	}
	f := float32(n)
	if math.IsInf(float64(f), 0) {
		q |= overflow
	}
	return asdu.MeasuredFloat{IOA: p.ioa, Value: f, Quality: q, Time: ts}
}

func clamp(n, lo, hi float64) (float64, bool) {
	switch {
	case n < lo:
		return lo, true
	case n > hi:
		return hi, true
	}
	return n, false
}

// changed tells whether a value is to be reported spontaneously against what was last reported: a quality that
// changed always is; a measured value or counter when it moved by its deadband (any move without one); the rest on
// any change. An integrated total without a deadband is reported on counter interrogation only.
func (p *point) changed(v value, stale bool) (reported, bool) {
	n, ok := number(v.v)
	q := quality(v.q, stale)
	if !ok {
		q |= asdu.QualityInvalid
	}
	now := reported{n: n, ok: ok, q: q}
	last := p.sent
	if last == nil {
		return now, false
	}
	if p.Type == TypeTotal && p.deadband() == 0 {
		return now, false
	}
	if last.q != q || last.ok != ok {
		return now, true
	}
	if !ok {
		return now, false
	}
	if measured[p.Type] {
		if db := p.deadband(); db > 0 {
			return now, math.Abs(n-last.n) >= db
		}
	}
	return now, n != last.n
}

var (
	errNotThisCommand = errors.New("not the command of this point")
	errNotPermitted   = errors.New("not a value the command may carry")
)

// commandOf tells whether an information object is this point's command (its select bit), and the value it writes to
// the tag, as the tag's type takes it. A step command steps from the tag's value now.
func (p *point) commandValue(o asdu.InformationObject, now value) (write any, sel bool, err error) {
	asInt := p.DataType == "int"
	switch c := o.(type) {
	case asdu.SingleCommand:
		if p.Type != TypeSingle {
			return nil, false, errNotThisCommand
		}
		if asInt {
			return boolInt(c.Value), c.Select, nil
		}
		return c.Value, c.Select, nil
	case asdu.DoubleCommand:
		if p.Type != TypeDouble {
			return nil, false, errNotThisCommand
		}
		if c.Value != asdu.DoubleOff && c.Value != asdu.DoubleOn {
			return nil, c.Select, errNotPermitted
		}
		if asInt {
			return int64(c.Value), c.Select, nil
		}
		return c.Value == asdu.DoubleOn, c.Select, nil
	case asdu.StepCommand:
		if p.Type != TypeStep {
			return nil, false, errNotThisCommand
		}
		n, ok := number(now.v)
		if !ok || quality(now.q, false) != 0 {
			return nil, c.Select, errors.New("the step position is not known now")
		}
		switch c.Value {
		case asdu.StepLower:
			n--
		case asdu.StepHigher:
			n++
		default:
			return nil, c.Select, errNotPermitted
		}
		if n < -64 || n > 63 {
			return nil, c.Select, errors.New("the step position is at its end")
		}
		return int64(n), c.Select, nil
	case asdu.BitstringCommand:
		if p.Type != TypeBitstring {
			return nil, false, errNotThisCommand
		}
		return int64(c.Value), false, nil
	case asdu.SetpointNormalized:
		if p.Type != TypeNormalized {
			return nil, false, errNotThisCommand
		}
		return c.Value.Float64(), c.Select, nil
	case asdu.SetpointScaled:
		if p.Type != TypeScaled {
			return nil, false, errNotThisCommand
		}
		if asInt {
			return int64(c.Value), c.Select, nil
		}
		return float64(c.Value), c.Select, nil
	case asdu.SetpointFloat:
		if p.Type != TypeFloat {
			return nil, false, errNotThisCommand
		}
		if asInt {
			if c.Value != float32(math.Trunc(float64(c.Value))) {
				return nil, c.Select, errors.New("an int tag takes a whole number")
			}
			return int64(c.Value), c.Select, nil
		}
		return float64(c.Value), c.Select, nil
	}
	return nil, false, errNotThisCommand
}

// errQualifier: a qualifier of command (QU) the standard reserves (4..31: IEC 60870-5-101 ed. 2, 7.2.6.26).
var errQualifier = errors.New("a qualifier of command the station does not know")

// qualifier is a single, double or step command's qualifier (QU), checked; a set point and a bitstring have none.
func qualifier(o asdu.InformationObject) (asdu.CommandQualifier, error) {
	var q asdu.CommandQualifier
	switch c := o.(type) {
	case asdu.SingleCommand:
		q = c.Qualifier
	case asdu.DoubleCommand:
		q = c.Qualifier
	case asdu.StepCommand:
		q = c.Qualifier
	}
	if q > asdu.QualifierPersistent {
		return q, errQualifier
	}
	return q, nil
}

// opposite is the state a pulse returns a single command's tag to.
func opposite(v any) any {
	switch x := v.(type) {
	case bool:
		return !x
	case int64:
		return 1 - x
	}
	return v
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Layout is how the station's ASDUs are laid out on its line: the field sizes, the largest ASDU, and whether time
// tags are IEC 101's three-octet CP24Time2a (M_SP_TA_1 ...) rather than CP56Time2a (M_SP_TB_1 ...).
type Layout struct {
	Params  asdu.Params
	MaxSize int
	CP24    bool
}

// IEC104 is IEC 104's layout.
var IEC104 = Layout{Params: asdu.IEC104, MaxSize: 249}

// short are the CP24Time2a types of the CP56Time2a monitor types.
var short = map[asdu.TypeID]asdu.TypeID{
	asdu.M_SP_TB_1: asdu.M_SP_TA_1, asdu.M_DP_TB_1: asdu.M_DP_TA_1, asdu.M_ST_TB_1: asdu.M_ST_TA_1, asdu.M_BO_TB_1: asdu.M_BO_TA_1,
	asdu.M_ME_TD_1: asdu.M_ME_TA_1, asdu.M_ME_TE_1: asdu.M_ME_TB_1, asdu.M_ME_TF_1: asdu.M_ME_TC_1, asdu.M_IT_TB_1: asdu.M_IT_TA_1,
}

// objectSize is how many octets one information object of a type takes in an ASDU (its IOA, its elements and its time
// tag): what decides how many fit in one.
func (l Layout) objectSize(t asdu.TypeID) int {
	size := l.ioaSize()
	switch t {
	case asdu.M_SP_NA_1, asdu.M_DP_NA_1, asdu.M_SP_TB_1, asdu.M_DP_TB_1:
		size++
	case asdu.M_ST_NA_1, asdu.M_ST_TB_1:
		size += 2
	case asdu.M_ME_NA_1, asdu.M_ME_NB_1, asdu.M_ME_TD_1, asdu.M_ME_TE_1:
		size += 3
	default: // bitstring, float, integrated total
		size += 5
	}
	if t.HasTimeTag() {
		if l.CP24 {
			size += 3
		} else {
			size += 7
		}
	}
	return size
}

func (l Layout) ioaSize() int {
	if l.Params.IOASize == 0 {
		return 3
	}
	return l.Params.IOASize
}

// header is the octets of an ASDU before its objects: type, variable structure qualifier, cause, common address.
func (l Layout) header() int {
	cot, ca := l.Params.CauseSize, l.Params.CommonAddrSize
	if cot == 0 {
		cot = 2
	}
	if ca == 0 {
		ca = 2
	}
	return 2 + cot + ca
}

func (l Layout) maxSize() int {
	if l.MaxSize <= 0 {
		return 249
	}
	return l.MaxSize
}

// pack puts information objects in as few ASDUs as hold them: consecutive objects of one type and common address
// share an ASDU while it has room. With CP24 the time-tagged ones go as their CP24Time2a types.
func (l Layout) pack(cause asdu.Cause, items []item) []*asdu.ASDU {
	var out []*asdu.ASDU
	var cur *asdu.ASDU
	room := 0
	for _, it := range items {
		t := asdu.TypeOf(it.obj)
		size := l.objectSize(t)
		if cur == nil || asdu.TypeOf(cur.Objects[0]) != t || cur.CommonAddr != it.ca || room < size || len(cur.Objects) >= 127 {
			cur = asdu.New(cause, it.ca, it.obj)
			out = append(out, cur)
			room = l.maxSize() - l.header() - size
			continue
		}
		cur.Objects = append(cur.Objects, it.obj)
		room -= size
	}
	if l.CP24 {
		for _, a := range out {
			if s, ok := short[a.Type]; ok {
				a.Type = s
			}
		}
	}
	return out
}

// item is an information object of a station.
type item struct {
	ca  asdu.CommonAddr
	obj asdu.InformationObject
}
