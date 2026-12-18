// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"encoding/json"
	"math"
	"time"

	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"
)

// dataTypeOf is the OPC UA DataType a tag's type is served as: json and array tags travel as JSON text.
func dataTypeOf(tagType string) uint32 {
	switch tagType {
	case "bool":
		return id.Boolean
	case "int":
		return id.Int64
	case "float":
		return id.Double
	}
	return id.String
}

// qualityLastUsable is the gateway quality of a value held after its source stopped (OPC DA 257: uncertain, last
// usable).
const qualityLastUsable = 257

// statusOf is the OPC UA status of a gateway quality (OPC DA codes, as core keeps them).
func statusOf(q int) ua.StatusCode {
	switch q {
	case 192, 2:
		return ua.StatusGood
	case 522:
		return ua.StatusBadNotConnected
	case 516:
		return ua.StatusBadOutOfService
	case qualityLastUsable:
		return ua.StatusUncertainLastUsableValue
	}
	return ua.StatusBad
}

// variantOf is a live value as the tag's DataType; nil for no value or one that does not convert.
func variantOf(tagType string, v any) *ua.Variant {
	if v == nil {
		return nil
	}
	switch dataTypeOf(tagType) {
	case id.Boolean:
		switch x := v.(type) {
		case bool:
			return ua.MustVariant(x)
		case float64:
			return ua.MustVariant(x != 0)
		}
		return nil
	case id.Int64:
		if f, ok := v.(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return ua.MustVariant(int64(f))
		}
		return nil
	case id.Double:
		if f, ok := v.(float64); ok {
			return ua.MustVariant(f)
		}
		return nil
	}
	if s, ok := v.(string); ok {
		return ua.MustVariant(s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return ua.MustVariant(string(b))
}

// dataValueOf is what a client reads of a tag: its live value, its quality as the status, and when it was read; no
// live value yet is Uncertain_InitialValue.
func dataValueOf(tagType string, l *live) *ua.DataValue {
	if l == nil {
		return &ua.DataValue{
			EncodingMask:    ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
			Status:          ua.StatusUncertainInitialValue,
			SourceTimestamp: time.Now(),
		}
	}
	dv := &ua.DataValue{
		EncodingMask:    ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
		Status:          statusOf(l.Q),
		SourceTimestamp: time.UnixMilli(l.T),
	}
	if v := variantOf(tagType, l.V); v != nil {
		dv.EncodingMask |= ua.DataValueValue
		dv.Value = v
	}
	return dv
}

// fromVariant is a written value as core takes it for the tag's type; ok is false when the client wrote another type
// (Bad_TypeMismatch). The server refuses a value that is not of the Variable's DataType before it gets here; an integer
// tag takes any integer type, a float tag Float and Double too, and a json or array tag its JSON text decoded.
func fromVariant(tagType string, v *ua.Variant) (any, bool) {
	if v == nil {
		return nil, false
	}
	x := v.Value()
	switch dataTypeOf(tagType) {
	case id.Boolean:
		b, ok := x.(bool)
		return b, ok
	case id.Int64:
		switch n := x.(type) {
		case int64:
			return n, true
		case int32:
			return int64(n), true
		case int16:
			return int64(n), true
		case int8:
			return int64(n), true
		case uint32:
			return int64(n), true
		case uint16:
			return int64(n), true
		case uint8:
			return int64(n), true
		}
		return nil, false
	case id.Double:
		switch n := x.(type) {
		case float64:
			return n, true
		case float32:
			return float64(n), true
		}
		return nil, false
	}
	s, ok := x.(string)
	if !ok {
		return nil, false
	}
	if tagType == "json" || tagType == "array" {
		var out any
		if json.Unmarshal([]byte(s), &out) == nil {
			return out, true
		}
	}
	return s, true
}
