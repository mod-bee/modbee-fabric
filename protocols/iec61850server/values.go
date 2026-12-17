// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// number is a tag's value as a number (a bool 0 or 1, text parsed); ok is false for none.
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
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// encode is a tag's value as the data attribute's basic type.
func encode(bType string, v any) (*mms.Value, error) {
	if v == nil {
		return nil, fmt.Errorf("no value")
	}
	if s, ok := v.(string); ok {
		switch {
		case strings.HasPrefix(bType, "VisString"), bType == "Octet64":
			return mms.NewVisibleString(s), nil
		case strings.HasPrefix(bType, "Unicode"):
			return mms.NewMmsString(s), nil
		}
	}
	n, ok := number(v)
	if !ok {
		return nil, fmt.Errorf("%v is not a number", v)
	}
	switch bType {
	case "BOOLEAN":
		return mms.NewBoolean(n != 0), nil
	case "Dbpos", "Tcmd":
		// A bool is off (01) or on (10); a number is the position's code (0 intermediate, 1 off, 2 on, 3 bad).
		code := int(n)
		if b, isBool := v.(bool); isBool {
			code = 1
			if b {
				code = 2
			}
		}
		if code < 0 || code > 3 {
			return nil, fmt.Errorf("%v is not a position (0–3)", v)
		}
		return mms.NewBitStringWithLength([]byte{byte(code) << 6}, 2), nil
	case "INT8", "INT16", "INT32", "INT64", "Enum", "INT24":
		return mms.NewInteger(int64(math.Round(n))), nil
	case "INT8U", "INT16U", "INT24U", "INT32U":
		if n < 0 {
			return nil, fmt.Errorf("%v is below 0", v)
		}
		return mms.NewUnsigned(uint64(math.Round(n))), nil
	case "FLOAT32":
		return mms.NewFloat32(float32(n)), nil
	case "FLOAT64":
		return mms.NewFloat64(n), nil
	case "Timestamp":
		return iec.EncodeTimestamp(iec.Timestamp{Time: time.UnixMilli(int64(n)).UTC()}), nil
	}
	if strings.HasPrefix(bType, "VisString") {
		return mms.NewVisibleString(strconv.FormatFloat(n, 'g', -1, 64)), nil
	}
	return nil, fmt.Errorf("a %s attribute does not take a tag's value", bType)
}

// decode is a client's value (a write or a control's ctlVal) as the tag's data type takes it.
func decode(v *mms.Value, dataType string) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("no value")
	}
	var n float64
	switch v.Type() {
	case mms.ValueTypeBoolean:
		b, _ := v.Bool()
		if dataType == "bool" {
			return b, nil
		}
		if b {
			n = 1
		}
	case mms.ValueTypeInteger:
		i, _ := v.Int64()
		n = float64(i)
	case mms.ValueTypeUnsigned:
		u, _ := v.Uint64()
		n = float64(u)
	case mms.ValueTypeFloat:
		n, _ = v.Float64()
	case mms.ValueTypeBitString:
		bits, _ := v.BitString()
		if len(bits) == 0 {
			return nil, fmt.Errorf("an empty bit string")
		}
		code := int(bits[0] >> 6)
		if dataType == "bool" {
			return code == 2, nil
		}
		n = float64(code)
	case mms.ValueTypeVisibleString, mms.ValueTypeMmsString:
		s, _ := v.VisibleString()
		if dataType == "string" {
			return s, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		n = f
	case mms.ValueTypeStructure:
		// An AnalogueValue: its f (or i).
		m, _ := v.Structure()
		if len(m) == 0 {
			return nil, fmt.Errorf("an empty structure")
		}
		return decode(m[0], dataType)
	default:
		return nil, fmt.Errorf("a %v value does not go to a tag", v.Type())
	}
	switch dataType {
	case "bool":
		return n != 0, nil
	case "int":
		return int64(math.Round(n)), nil
	case "string":
		return strconv.FormatFloat(n, 'g', -1, 64), nil
	}
	return n, nil
}

// quality is the gateway's quality as IEC 61850's (7-3 6.2): Good is good; a value the gateway holds from before
// (last known, stale, uncertain) is questionable with old data; a device not connected is invalid with a failure;
// anything else bad is invalid. A server that lost core's values marks every value questionable with old data.
func quality(q int, stale bool) iec.Quality {
	var out iec.Quality
	switch {
	case q == drv.QualityGood || q == 2:
	case q == drv.QualityNotConnected:
		out = iec.Quality(0).WithValidity(iec.ValidityInvalid) | iec.QualityFailure
	case q == drv.QualityLastKnown || q == drv.QualityStale || (q >= 64 && q < 192):
		out = iec.Quality(0).WithValidity(iec.ValidityQuestionable) | iec.QualityOldData
	default:
		out = iec.Quality(0).WithValidity(iec.ValidityInvalid)
	}
	if stale && out.Validity() == iec.ValidityGood {
		out = out.WithValidity(iec.ValidityQuestionable) | iec.QualityOldData
	}
	return out
}

// stamp is a value's time as an attribute's t: when core read it, or now when it has no time.
func stamp(ms int64) *mms.Value {
	t := time.Now()
	if ms > 0 {
		t = time.UnixMilli(ms)
	}
	return iec.EncodeTimestamp(iec.Timestamp{Time: t.UTC()})
}
