// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/otfabric/go-canbus/arxml"
	"github.com/otfabric/go-canbus/candb"
	"github.com/otfabric/go-canbus/dbc"
	"github.com/otfabric/go-canbus/kcd"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// parseDatabase reads a CAN database in whichever of its formats it is: AUTOSAR ARXML or KCD (XML), else DBC.
func parseDatabase(text string) (*candb.Database, error) {
	src := []byte(strings.TrimSpace(text))
	var (
		db  *candb.Database
		err error
	)
	switch {
	case bytes.HasPrefix(src, []byte("<")) && bytes.Contains(src, []byte("<AUTOSAR")):
		db, _, err = arxml.Parse(bytes.NewReader(src))
	case bytes.HasPrefix(src, []byte("<")):
		db, _, err = kcd.Parse(bytes.NewReader(src))
	default:
		db, _, err = dbc.ParseBytes(src)
	}
	if err != nil {
		return nil, fmt.Errorf("the CAN database: %w", err)
	}
	if len(db.Messages) == 0 {
		return nil, errors.New("the CAN database defines no messages")
	}
	return db, nil
}

// signalOf is the message and signal a point names in the connection's database.
func (c *conn) signalOf(p point) (*candb.Message, *candb.Signal, error) {
	if c.db == nil {
		return nil, nil, fmt.Errorf("%s names a signal, and the connection has no CAN database", p.address())
	}
	m := c.db.MessageByName(p.message)
	if m == nil {
		return nil, nil, fmt.Errorf("the CAN database has no message %s", p.message)
	}
	s := m.Signal(p.signal)
	if s == nil {
		return nil, nil, fmt.Errorf("the CAN database's message %s has no signal %s", p.message, p.signal)
	}
	return m, s, nil
}

func messageKey(m *candb.Message) key {
	return key{id: uint32(m.ID), ext: m.Extended}
}

// active: the payload carries the signal (each multiplexer switch above it selects it).
func active(m *candb.Message, s *candb.Signal, data []byte) bool {
	for s.Multiplexer != "" {
		sw := m.Signal(s.Multiplexer)
		if sw == nil {
			return false
		}
		v, err := sw.Extract(data)
		if err != nil || !s.ActiveFor(v) {
			return false
		}
		s = sw
	}
	return true
}

// topSwitch is a multiplexed message's own multiplexer switch (nil for a message that is not multiplexed).
func topSwitch(m *candb.Message) *candb.Signal {
	for _, s := range m.Signals {
		if s.IsMultiplexer && s.Multiplexer == "" {
			return s
		}
	}
	return nil
}

// identity: the signal's raw value is its value (an integer with factor 1 and offset 0).
func identity(s *candb.Signal) bool {
	return s.ValueType == candb.Integer && s.Factor == 1 && s.Offset == 0
}

// signalValue is a signal's value in a payload as the point's wire type reads it.
func signalValue(p point, s *candb.Signal, data []byte) (any, error) {
	v, err := s.Decode(data)
	if err != nil {
		return nil, err
	}
	var x any
	switch p.wire {
	case pb.WireType_BOOL:
		return v.Raw != 0, nil
	case pb.WireType_STRING:
		if v.Label != "" {
			return v.Label, nil
		}
		if identity(s) {
			return s.RawString(v), nil
		}
		return strconv.FormatFloat(v.Physical, 'g', -1, 64), nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return v.Physical, nil
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		if identity(s) {
			x = v.Signed
			if !s.Signed && v.Raw > math.MaxInt64 {
				return nil, fmt.Errorf("%d does not fit a %s", v.Raw, strings.ToLower(p.wire.String()))
			}
		} else {
			x = int64(math.Round(v.Physical))
		}
	default:
		switch {
		case identity(s) && !s.Signed:
			x = v.Raw
		case identity(s):
			if v.Signed < 0 {
				return nil, fmt.Errorf("%d does not fit a %s", v.Signed, strings.ToLower(p.wire.String()))
			}
			x = uint64(v.Signed)
		default:
			if v.Physical < 0 {
				return nil, fmt.Errorf("%v does not fit a %s", v.Physical, strings.ToLower(p.wire.String()))
			}
			x = uint64(math.Round(v.Physical))
		}
	}
	if _, err := drv.EncodeBE(p.wire, x); err != nil {
		return nil, err
	}
	return x, nil
}

// rawOf is the bit pattern a written value gives a signal: a number is its physical value (exact for an integer
// signal with factor 1 and offset 0), a bool 1 or 0, a string one of its value descriptions.
func rawOf(s *candb.Signal, v any) (uint64, error) {
	phys := func(f float64) (uint64, error) {
		if !s.InRange(f) {
			return 0, fmt.Errorf("%v is outside %s's range, %v to %v", f, s.Name, s.Minimum, s.Maximum)
		}
		return s.RawFromPhysical(f)
	}
	switch x := v.(type) {
	case bool:
		if x {
			return s.RawFromUint(1)
		}
		return s.RawFromUint(0)
	case string:
		raw, ok := s.LabelValue(x)
		if !ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return phys(f)
			}
			var names []string
			for _, d := range s.Values {
				names = append(names, d.Description)
			}
			return 0, fmt.Errorf("%q is not one of %s's values (%s)", x, s.Name, strings.Join(names, ", "))
		}
		return s.RawFromInt(raw)
	case int64:
		if identity(s) {
			if !s.Signed && x >= 0 {
				return s.RawFromUint(uint64(x))
			}
			return s.RawFromInt(x)
		}
		return phys(float64(x))
	case uint64:
		if identity(s) && !s.Signed {
			return s.RawFromUint(x)
		}
		if identity(s) && x <= math.MaxInt64 {
			return s.RawFromInt(int64(x))
		}
		return phys(float64(x))
	case float64:
		return phys(x)
	}
	return 0, fmt.Errorf("%v (%T) is not a value a signal takes", v, v)
}

// setSignal writes a signal's raw value over a payload of its message (base; zeros to the message's length), first
// setting each multiplexer switch above it to a value that selects it when the payload does not carry it yet.
func setSignal(m *candb.Message, s *candb.Signal, base []byte, raw uint64) ([]byte, error) {
	out := slices.Clone(base)
	if n := max(m.Length, s.Span()); len(out) < n {
		out = append(out, make([]byte, n-len(out))...)
	}
	if !active(m, s, out) {
		for at := s; at.Multiplexer != ""; {
			sw := m.Signal(at.Multiplexer)
			if sw == nil || len(at.MuxValues) == 0 {
				return nil, fmt.Errorf("%s's multiplexer is not in the database", at.Name)
			}
			if err := sw.Insert(out, at.MuxValues[0].Low); err != nil {
				return nil, err
			}
			at = sw
		}
	}
	if err := s.Insert(out, raw); err != nil {
		return nil, err
	}
	return out, nil
}

// signalWire is the wire type a signal reads as by itself: a bit as a bool, an integer with factor 1 and offset 0 as an
// integer, anything else as a float.
func signalWire(s *candb.Signal) pb.WireType {
	switch {
	case s.Length == 1 && identity(s) && !s.Signed:
		return pb.WireType_BOOL
	case identity(s) && s.Signed:
		return pb.WireType_INT64
	case identity(s):
		return pb.WireType_UINT64
	}
	return pb.WireType_FLOAT64
}

// describe is a signal as a browse shows it: its unit, comment and value descriptions.
func describe(s *candb.Signal) string {
	var parts []string
	if s.Unit != "" {
		parts = append(parts, s.Unit)
	}
	if s.Comment != "" {
		parts = append(parts, s.Comment)
	}
	if len(s.Values) > 0 {
		var vs []string
		for _, d := range s.Values {
			vs = append(vs, fmt.Sprintf("%d %s", d.Value, d.Description))
		}
		parts = append(parts, "values: "+strings.Join(vs, ", "))
	}
	if s.Multiplexer != "" {
		parts = append(parts, "multiplexed by "+s.Multiplexer)
	}
	return strings.Join(parts, "; ")
}
