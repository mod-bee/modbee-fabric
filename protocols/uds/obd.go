// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
)

// live is a value of the emissions diagnostics' live data (service 01), which every road vehicle numbers alike.
type live struct {
	pid   byte
	index int // which of the PID's values, from 1
	name  string
	unit  string
	// at is the value's first byte, from 0, and size its bytes; mask picks bits of a single one.
	at, size      int
	mask          byte
	signed        bool
	scale, offset float64
	texts         map[uint64]string
	// has is the bit of the first byte that says whether the value is there (0: it always is).
	has  byte
	code bool // a fault's code
}

const percent = 100.0 / 255

var lives = func() []live {
	a := func(pid byte, name, unit string, scale, offset float64) live {
		return live{pid: pid, index: 1, name: name, unit: unit, size: 1, scale: scale, offset: offset}
	}
	w := func(pid byte, name, unit string, scale, offset float64) live {
		v := a(pid, name, unit, scale, offset)
		v.size = 2
		return v
	}
	nth := func(v live, index, at int) live { v.index, v.at = index, at; return v }
	signed := func(v live) live { v.signed = true; return v }
	gated := func(v live, bit byte) live { v.has = bit; return v }
	list := []live{
		{pid: 0x01, index: 1, name: "Malfunction lamp", size: 1, mask: 0x80, scale: 1},
		{pid: 0x01, index: 2, name: "Number of stored faults", size: 1, mask: 0x7F, scale: 1},
		{pid: 0x02, index: 1, name: "Fault that stored the freeze frame", size: 2, scale: 1, code: true},
		{pid: 0x03, index: 1, name: "Fuel system", size: 1, scale: 1, texts: map[uint64]string{0: "off", 1: "open loop, engine cold", 2: "closed loop",
			4: "open loop, by load or deceleration", 8: "open loop, by a fault", 16: "closed loop, with a fault in it"}},
		a(0x04, "Engine load", "%", percent, 0),
		a(0x05, "Coolant temperature", "°C", 1, -40),
		a(0x06, "Short-term fuel trim, bank 1", "%", 1/1.28, -100),
		a(0x07, "Long-term fuel trim, bank 1", "%", 1/1.28, -100),
		a(0x08, "Short-term fuel trim, bank 2", "%", 1/1.28, -100),
		a(0x09, "Long-term fuel trim, bank 2", "%", 1/1.28, -100),
		a(0x0A, "Fuel pressure", "kPa", 3, 0),
		a(0x0B, "Intake manifold pressure", "kPa", 1, 0),
		w(0x0C, "Engine speed", "rpm", 0.25, 0),
		a(0x0D, "Vehicle speed", "km/h", 1, 0),
		a(0x0E, "Ignition timing", "°", 0.5, -64),
		a(0x0F, "Intake air temperature", "°C", 1, -40),
		w(0x10, "Intake air flow", "g/s", 0.01, 0),
		a(0x11, "Throttle position", "%", percent, 0),
		w(0x1F, "Time since engine start", "s", 1, 0),
		w(0x21, "Distance with the malfunction lamp on", "km", 1, 0),
		w(0x22, "Fuel rail pressure over the manifold's", "kPa", 0.079, 0),
		w(0x23, "Fuel rail pressure", "kPa", 10, 0),
		a(0x2C, "Exhaust gas recirculation asked for", "%", percent, 0),
		a(0x2D, "Exhaust gas recirculation error", "%", 1/1.28, -100),
		a(0x2E, "Fuel vapour purge asked for", "%", percent, 0),
		a(0x2F, "Fuel level", "%", percent, 0),
		a(0x30, "Warm-ups since the faults were cleared", "", 1, 0),
		w(0x31, "Distance since the faults were cleared", "km", 1, 0),
		signed(w(0x32, "Fuel vapour pressure", "Pa", 0.25, 0)),
		a(0x33, "Air pressure", "kPa", 1, 0),
		w(0x3C, "Catalyst temperature, bank 1 sensor 1", "°C", 0.1, -40),
		w(0x3D, "Catalyst temperature, bank 2 sensor 1", "°C", 0.1, -40),
		w(0x3E, "Catalyst temperature, bank 1 sensor 2", "°C", 0.1, -40),
		w(0x3F, "Catalyst temperature, bank 2 sensor 2", "°C", 0.1, -40),
		w(0x42, "Control unit voltage", "V", 0.001, 0),
		w(0x43, "Absolute engine load", "%", percent, 0),
		w(0x44, "Air-fuel ratio asked for", "", 2.0/65536, 0),
		a(0x45, "Relative throttle position", "%", percent, 0),
		a(0x46, "Ambient air temperature", "°C", 1, -40),
		a(0x47, "Throttle position B", "%", percent, 0),
		a(0x48, "Throttle position C", "%", percent, 0),
		a(0x49, "Accelerator pedal position D", "%", percent, 0),
		a(0x4A, "Accelerator pedal position E", "%", percent, 0),
		a(0x4B, "Accelerator pedal position F", "%", percent, 0),
		a(0x4C, "Throttle asked for", "%", percent, 0),
		w(0x4D, "Time with the malfunction lamp on", "min", 1, 0),
		w(0x4E, "Time since the faults were cleared", "min", 1, 0),
		{pid: 0x51, index: 1, name: "Fuel", size: 1, scale: 1, texts: map[uint64]string{0: "not available", 1: "petrol", 2: "methanol", 3: "ethanol", 4: "diesel",
			5: "LPG", 6: "CNG", 7: "propane", 8: "electric"}},
		a(0x52, "Ethanol in the fuel", "%", percent, 0),
		w(0x53, "Absolute fuel vapour pressure", "kPa", 0.005, 0),
		signed(w(0x54, "Fuel vapour pressure, wide range", "Pa", 1, 0)),
		w(0x59, "Absolute fuel rail pressure", "kPa", 10, 0),
		a(0x5A, "Relative accelerator pedal position", "%", percent, 0),
		a(0x5B, "Hybrid battery charge", "%", percent, 0),
		a(0x5C, "Engine oil temperature", "°C", 1, -40),
		w(0x5D, "Fuel injection timing", "°", 1.0/128, -210),
		w(0x5E, "Fuel rate", "L/h", 0.05, 0),
		a(0x61, "Engine torque asked for", "%", 1, -125),
		a(0x62, "Engine torque", "%", 1, -125),
		w(0x63, "Reference engine torque", "Nm", 1, 0),
		gated(nth(w(0x66, "Intake air flow, sensor A", "g/s", 1.0/32, 0), 1, 1), 1),
		gated(nth(w(0x66, "Intake air flow, sensor B", "g/s", 1.0/32, 0), 2, 3), 2),
		gated(nth(a(0x67, "Coolant temperature, sensor 1", "°C", 1, -40), 1, 1), 1),
		gated(nth(a(0x67, "Coolant temperature, sensor 2", "°C", 1, -40), 2, 2), 2),
		{pid: 0xA6, index: 1, name: "Odometer", unit: "km", size: 4, scale: 0.1},
	}
	for i := byte(0); i < 8; i++ {
		sensor := fmt.Sprintf("Oxygen sensor %d", i+1)
		list = append(list, a(0x14+i, sensor+", voltage", "V", 0.005, 0), nth(a(0x14+i, sensor+", fuel trim", "%", 1/1.28, -100), 2, 1),
			w(0x24+i, sensor+", ratio", "", 2.0/65536, 0), nth(w(0x24+i, sensor+", voltage, wide range", "V", 8.0/65536, 0), 2, 2),
			w(0x34+i, sensor+", ratio by current", "", 2.0/65536, 0), nth(w(0x34+i, sensor+", current", "mA", 1.0/256, -128), 2, 2))
	}
	return list
}()

// Value is a value every road vehicle has under the same number.
type Value struct {
	// Number is its address without the kind before it: 0C, or 14/2 for the second value of one number.
	Number, Name, Unit string
	Wire               pb.WireType
}

// asked are the numbers people ask for most.
var asked = []byte{0x0C, 0x0D, 0x05, 0x04, 0x2F, 0x42, 0x5C, 0x11, 0x0F, 0x46, 0x5E, 0x1F, 0xA6, 0x01}

// Values are the live data the driver knows by its number: what is asked for most, then the others by their number.
func Values() []Value {
	all := slices.Clone(lives)
	rank := func(v live) int {
		if i := slices.Index(asked, v.pid); i >= 0 {
			return i
		}
		return len(asked) + int(v.pid)
	}
	slices.SortStableFunc(all, func(a, b live) int { return rank(a) - rank(b) })
	out := make([]Value, len(all))
	for i, v := range all {
		n := fmt.Sprintf("%02X", v.pid)
		if v.index > 1 {
			n += fmt.Sprintf("/%d", v.index)
		}
		out[i] = Value{Number: n, Name: v.name, Unit: v.unit, Wire: v.wire()}
	}
	return out
}

// Identifiers are the data identifiers ISO 14229-1 gives a meaning, and Vehicle what the emissions diagnostics know of a
// vehicle: each by its number and its name.
func Identifiers() []Value {
	out := make([]Value, len(identifiers))
	for i, k := range identifiers {
		out[i] = Value{Number: fmt.Sprintf("%04X", k.id), Name: k.name}
	}
	return out
}

func Vehicle() []Value {
	out := make([]Value, len(about))
	for i, k := range about {
		out[i] = Value{Number: fmt.Sprintf("%02X", k.info), Name: k.name}
	}
	return out
}

func livesOf(pid byte) []*live {
	var out []*live
	for i := range lives {
		if lives[i].pid == pid {
			out = append(out, &lives[i])
		}
	}
	return out
}

// isBool: one bit is a yes or no.
func (v *live) isBool() bool { return v.mask != 0 && v.mask&(v.mask-1) == 0 }

func (v *live) isText() bool { return v.code || v.texts != nil }

// wire is the type a browse offers.
func (v *live) wire() pb.WireType {
	switch {
	case v.isBool():
		return pb.WireType_BOOL
	case v.isText():
		return pb.WireType_STRING
	case v.scale == 1 && v.offset == 0 && !v.signed:
		return map[int]pb.WireType{1: pb.WireType_UINT8, 2: pb.WireType_UINT16, 4: pb.WireType_UINT32}[v.size]
	}
	return pb.WireType_FLOAT64
}

func (v *live) take(w pb.WireType, data []byte) (any, error) {
	if len(data) < v.at+v.size {
		return nil, fmt.Errorf("the answer has %d bytes", len(data))
	}
	if v.has != 0 && data[0]&v.has == 0 {
		return nil, fmt.Errorf("the vehicle has no %s", strings.ToLower(v.name[:1])+v.name[1:])
	}
	if v.code {
		if data[0] == 0 && data[1] == 0 {
			return "", nil
		}
		return code(data[:2]), nil
	}
	var raw uint64
	for _, b := range data[v.at : v.at+v.size] {
		raw = raw<<8 | uint64(b)
	}
	if v.mask != 0 {
		for m := v.mask; m&1 == 0; m >>= 1 {
			raw >>= 1
		}
		raw &= uint64(v.mask) >> shift(v.mask)
	}
	f := float64(raw)
	if v.signed && raw>>(8*v.size-1) == 1 {
		f -= float64(uint64(1) << (8 * v.size))
	}
	if t := v.texts[raw]; t != "" && w == pb.WireType_STRING {
		return t, nil
	}
	return can.Shape(w, tidy(f*v.scale+v.offset), raw, nil)
}

func shift(m byte) (n int) {
	for ; m&1 == 0; m >>= 1 {
		n++
	}
	return n
}

// lay is take the other way: the value as the vehicle's bytes, over base.
func (v *live) lay(base []byte, x any) ([]byte, error) {
	out := append([]byte(nil), base...)
	for len(out) < v.at+v.size {
		out = append(out, 0)
	}
	if v.has != 0 {
		out[0] |= v.has
	}
	if v.code {
		text, _ := x.(string)
		if strings.TrimSpace(text) == "" {
			out[0], out[1] = 0, 0
			return out, nil
		}
		b, _, err := parseCode(text)
		if err != nil {
			return nil, err
		}
		copy(out, b[:2])
		return out, nil
	}
	f, err := v.number(x)
	if err != nil {
		return nil, err
	}
	n := math.Round((f - v.offset) / v.scale)
	low, high := 0.0, float64(uint64(1)<<(8*v.size)-1)
	switch {
	case v.mask != 0:
		high = float64(v.mask >> shift(v.mask))
	case v.signed:
		low, high = -float64(uint64(1)<<(8*v.size-1)), float64(uint64(1)<<(8*v.size-1)-1)
	}
	if n < low || n > high {
		return nil, fmt.Errorf("%s is %v to %v %s, not %v", v.name, tidy(low*v.scale+v.offset), tidy(high*v.scale+v.offset), v.unit, f)
	}
	raw := uint64(int64(n))
	if v.mask != 0 {
		out[v.at] = out[v.at]&^v.mask | byte(raw)<<shift(v.mask)
		return out, nil
	}
	for i := v.size - 1; i >= 0; i-- {
		out[v.at+i] = byte(raw)
		raw >>= 8
	}
	return out, nil
}

func (v *live) number(x any) (float64, error) {
	if s, ok := x.(string); ok {
		for n, t := range v.texts {
			if strings.EqualFold(t, strings.TrimSpace(s)) {
				return float64(n), nil
			}
		}
	}
	return can.Number(x, nil)
}
