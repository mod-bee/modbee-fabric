// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// value is what a point holds: a string, bool, float64, time.Time or a decoded JSON document, and when it came.
type value struct {
	v  any
	at time.Time
}

// pbValue is v as the item's wire type reads it; a value the wire type cannot carry reads bad.
func pbValue(it *pb.Item, v value) *pb.Value {
	ts := v.at.UnixMilli()
	out, err := asWire(v.v, it.GetWireType())
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, ts)
	}
	return drv.ToValue(it.GetItemId(), out, ts)
}

// asWire turns a point's value into what the wire type carries: a number for the numbers (a numeric text too: OCPP
// 1.6 sends its readings as text), true/false for a bool, text for a string, the document for json, milliseconds for
// a datetime.
func asWire(v any, w pb.WireType) (any, error) {
	if n, ok := v.(json.Number); ok {
		v = string(n)
		if f, err := n.Float64(); err == nil && w != pb.WireType_STRING {
			v = f
		}
	}
	switch w {
	case pb.WireType_BOOL:
		switch x := v.(type) {
		case bool:
			return x, nil
		case float64:
			return x != 0, nil
		case string:
			// A command's answer read as a bool: whether the station carried it out.
			switch strings.ToLower(strings.TrimSpace(x)) {
			case "true", "1", "on", "yes", "accepted", "unlocked", "scheduled", "rebootrequired", "acceptedcanceled":
				return true, nil
			case "false", "0", "off", "no", "rejected":
				return false, nil
			}
		}
		return nil, fmt.Errorf("%v is not a bool", v)
	case pb.WireType_STRING:
		switch x := v.(type) {
		case string:
			return x, nil
		case time.Time:
			return x.UTC().Format(time.RFC3339Nano), nil
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64), nil
		case bool:
			return strconv.FormatBool(x), nil
		}
		raw, err := json.Marshal(v)
		return string(raw), err
	case pb.WireType_BYTES:
		if s, ok := v.(string); ok {
			return []byte(s), nil
		}
		return json.Marshal(v)
	case pb.WireType_JSON:
		if t, ok := v.(time.Time); ok {
			return t.UTC().Format(time.RFC3339Nano), nil
		}
		return v, nil
	case pb.WireType_DATETIME:
		switch x := v.(type) {
		case time.Time:
			return x.UnixMilli(), nil
		case string:
			t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(x))
			return t.UnixMilli(), err
		}
		return nil, fmt.Errorf("%v is not a time", v)
	}
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case bool:
		if x {
			f = 1
		}
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", x)
		}
		f = p
	case time.Time:
		f = float64(x.UnixMilli())
	default:
		return nil, fmt.Errorf("%v is not a number", v)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%v is not a number", f)
	}
	switch w {
	case pb.WireType_FLOAT32:
		if math.Abs(f) > math.MaxFloat32 {
			return nil, fmt.Errorf("%v is out of float32's range", f)
		}
		return float64(float32(f)), nil
	case pb.WireType_FLOAT64:
		return f, nil
	}
	lo, hi, unsigned := intRange(w)
	if f != math.Trunc(f) || f < lo || f > hi {
		return nil, fmt.Errorf("%v is not a whole number in %s's range", f, w)
	}
	if unsigned {
		return uint64(f), nil
	}
	return int64(f), nil
}

func intRange(w pb.WireType) (lo, hi float64, unsigned bool) {
	switch w {
	case pb.WireType_INT8:
		return math.MinInt8, math.MaxInt8, false
	case pb.WireType_UINT8:
		return 0, math.MaxUint8, true
	case pb.WireType_INT16:
		return math.MinInt16, math.MaxInt16, false
	case pb.WireType_UINT16:
		return 0, math.MaxUint16, true
	case pb.WireType_INT32:
		return math.MinInt32, math.MaxInt32, false
	case pb.WireType_UINT32:
		return 0, math.MaxUint32, true
	case pb.WireType_UINT64:
		return 0, math.MaxUint64, true
	}
	return math.MinInt64, math.MaxInt64, false
}

// written is a written value as Go has it (bool, int64, uint64, float64, string, []byte or a JSON document).
func written(wi *pb.WriteItem) (any, error) {
	if wi.GetValue() == nil {
		return nil, fmt.Errorf("no value")
	}
	return drv.FromValue(wi.GetValue())
}

// text is a written value as OCPP text: a configuration value, an idTag, a URL.
func text(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// number is a written value as a number.
func number(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	case []byte:
		return strconv.ParseFloat(strings.TrimSpace(string(x)), 64)
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

// scaled is a sampled value in its unit's base unit: kWh → Wh, kW → W, kvar → var, kVA → VA, kvarh → varh, and a 2.x
// multiplier (a power of ten) applied. The power of ten moves the decimal point of the value as written, so 7.4 kW is
// 7400 W exactly.
func scaled(v float64, unit string, multiplier int) (float64, string) {
	shift := multiplier
	switch unit {
	case "kWh", "kW", "kvar", "kVA", "kvarh":
		shift += 3
		unit = unit[1:]
	}
	if shift == 0 {
		return v, unit
	}
	mantissa, exp, _ := strings.Cut(strconv.FormatFloat(v, 'e', -1, 64), "e")
	e, _ := strconv.Atoi(exp)
	out, err := strconv.ParseFloat(mantissa+"e"+strconv.Itoa(e+shift), 64)
	if err != nil {
		return v * math.Pow10(shift), unit
	}
	return out, unit
}
