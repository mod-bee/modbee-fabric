// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// quality maps an IEC 61850 quality to the gateway's: invalid or test values are bad, old or blocked ones stale,
// questionable or substituted ones the last known.
func quality(q iec.Quality) uint32 {
	switch {
	case q.Validity() == iec.ValidityInvalid || q.Has(iec.QualityTest):
		return drv.QualityBad
	case q.Has(iec.QualityOldData) || q.Has(iec.QualityOperatorBlocked):
		return drv.QualityStale
	case q.Validity() == iec.ValidityQuestionable || q.Has(iec.QualitySourceSubstituted):
		return drv.QualityLastKnown
	}
	return drv.QualityGood
}

// decodeQuality: a quality bit string as IEC 61850 reads it.
func decodeQuality(v *mms.Value) (iec.Quality, error) { return iec.DecodeQuality(v) }

// qualityText: a quality as JSON (validity and the detail flags set).
func qualityText(q iec.Quality) map[string]any {
	v := map[iec.Validity]string{iec.ValidityGood: "good", iec.ValidityInvalid: "invalid", iec.ValidityReserved: "reserved", iec.ValidityQuestionable: "questionable"}[q.Validity()]
	out := map[string]any{"validity": v}
	for f, name := range map[iec.Quality]string{
		iec.QualityOverflow: "overflow", iec.QualityOutOfRange: "outOfRange", iec.QualityBadReference: "badReference",
		iec.QualityOscillatory: "oscillatory", iec.QualityFailure: "failure", iec.QualityOldData: "oldData",
		iec.QualityInconsistent: "inconsistent", iec.QualityInaccurate: "inaccurate", iec.QualitySourceSubstituted: "substituted",
		iec.QualityTest: "test", iec.QualityOperatorBlocked: "operatorBlocked",
	} {
		if q.Has(f) {
			out[name] = true
		}
	}
	return out
}

// bitsValue: a bit string as a number, its first bit the most significant (a Dbpos "10" is 2, on).
func bitsValue(b []byte, n int) uint64 {
	var u uint64
	for i := 0; i < n && i < 64; i++ {
		u <<= 1
		if b[i/8]&(0x80>>(i%8)) != 0 {
			u |= 1
		}
	}
	return u
}

// bitsOf: a number as a bit string of n bits (bitsValue's inverse).
func bitsOf(u uint64, n int) []byte {
	out := make([]byte, (n+7)/8)
	for i := n - 1; i >= 0; i-- {
		if u&1 != 0 {
			out[i/8] |= 0x80 >> (i % 8)
		}
		u >>= 1
	}
	return out
}

func bitText(b []byte, n int) string {
	var s strings.Builder
	for i := 0; i < n; i++ {
		if b[i/8]&(0x80>>(i%8)) != 0 {
			s.WriteByte('1')
		} else {
			s.WriteByte('0')
		}
	}
	return s.String()
}

// goValue: an MMS value as a plain Go value (a structure as an object of its named members when its type is known,
// else a list; a quality "q" as its validity and flags; times as time.Time).
func goValue(v *mms.Value, ts *mms.TypeSpec, name string) any {
	if v == nil {
		return nil
	}
	switch v.Type() {
	case mms.ValueTypeBoolean:
		b, _ := v.Bool()
		return b
	case mms.ValueTypeInteger:
		i, _ := v.Int64()
		return i
	case mms.ValueTypeUnsigned:
		u, _ := v.Uint64()
		return u
	case mms.ValueTypeFloat, mms.ValueTypeReal:
		f, ok := v.Float64()
		if !ok {
			f, _ = v.Real()
		}
		return f
	case mms.ValueTypeBitString:
		b, _ := v.BitString()
		n, _ := v.BitStringLength()
		if (name == "q" && n >= 13) || (name == "" && n == 13) { // a member with no name and 13 bits is a quality
			if q, err := iec.DecodeQuality(v); err == nil {
				return qualityText(q)
			}
		}
		if n == 2 { // a double point (Dbpos): 0 intermediate, 1 off, 2 on, 3 bad
			return position(bitsValue(b, n))
		}
		if n <= 64 {
			return bitsValue(b, n)
		}
		return bitText(b, n)
	case mms.ValueTypeBooleanArray:
		b, n, _ := v.BooleanArray()
		return bitText(b, n)
	case mms.ValueTypeOctetString:
		b, _ := v.OctetString()
		return b
	case mms.ValueTypeVisibleString:
		s, _ := v.VisibleString()
		return s
	case mms.ValueTypeMmsString:
		s, _ := v.MmsString()
		return s
	case mms.ValueTypeUTCTime:
		t, _ := v.UTCTime()
		return t.UTC()
	case mms.ValueTypeBinaryTime:
		ms, _ := v.BinaryTime()
		return time.UnixMilli(ms).UTC()
	case mms.ValueTypeGeneralizedTime:
		t, _ := v.GeneralizedTime()
		return t.UTC()
	case mms.ValueTypeBCD:
		i, _ := v.BCD()
		return i
	case mms.ValueTypeObjectIdentifier:
		oid, _ := v.ObjectIdentifier()
		parts := make([]string, len(oid))
		for i, a := range oid {
			parts[i] = strconv.Itoa(a)
		}
		return strings.Join(parts, ".")
	case mms.ValueTypeStructure:
		els, _ := v.Structure()
		if ts != nil && ts.Type == mms.ValueTypeStructure && len(ts.Elements) == len(els) {
			out := make(map[string]any, len(els))
			for i, e := range els {
				t := ts.Elements[i].Type
				out[ts.Elements[i].Name] = goValue(e, &t, ts.Elements[i].Name)
			}
			return out
		}
		out := make([]any, len(els))
		for i, e := range els {
			out[i] = goValue(e, nil, "")
		}
		return out
	case mms.ValueTypeArray:
		els, _ := v.ArrayElements()
		var et *mms.TypeSpec
		if ts != nil && ts.Type == mms.ValueTypeArray {
			et = ts.Element
		}
		out := make([]any, len(els))
		for i, e := range els {
			out[i] = goValue(e, et, "")
		}
		return out
	case mms.ValueTypeDataAccessError:
		c, _ := v.DataAccessErr()
		return map[string]any{"error": c.String()}
	}
	return v.String()
}

// jsonable: a Go value as JSON takes it (times as RFC 3339, octets as hex).
func jsonable(v any) any {
	switch x := v.(type) {
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case []byte:
		return hex.EncodeToString(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = jsonable(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonable(e)
		}
		return out
	}
	return v
}

// position: a double point's code (Dbpos, a bit string of 2 bits): 0 intermediate, 1 off, 2 on, 3 bad. Read as a
// number it is the code; read as a bool, on is true and off false, and intermediate or bad is no value.
type position uint64

// errPosition: a double point between positions or bad, read as a bool.
var errPosition = errors.New("the position is intermediate or bad")

// asWire: a Go value as the point's wire type reads it, or an error.
func asWire(v any, w pb.WireType) (any, error) {
	if w == pb.WireType_JSON {
		return jsonable(v), nil
	}
	switch x := v.(type) {
	case position:
		if w == pb.WireType_BOOL {
			switch x {
			case 2:
				return true, nil
			case 1:
				return false, nil
			}
			return nil, errPosition
		}
	case time.Time:
		if w == pb.WireType_DATETIME || w == pb.WireType_STRING {
			return x.Format(time.RFC3339Nano), nil
		}
		if w == pb.WireType_INT64 || w == pb.WireType_FLOAT64 {
			return x.UnixMilli(), nil
		}
		return nil, fmt.Errorf("a time is not read as %s", wireName(w))
	case map[string]any, []any:
		return nil, errors.New("a structure is read as json")
	case []byte:
		switch w {
		case pb.WireType_BYTES:
			return x, nil
		case pb.WireType_STRING:
			return hex.EncodeToString(x), nil
		}
		return nil, fmt.Errorf("an octet string is not read as %s", wireName(w))
	case string:
		switch w {
		case pb.WireType_STRING:
			return x, nil
		case pb.WireType_BYTES:
			return []byte(x), nil
		}
		return nil, fmt.Errorf("a text is not read as %s", wireName(w))
	}
	f, i, u, isBool, err := number(v)
	if err != nil {
		return nil, err
	}
	switch w {
	case pb.WireType_BOOL:
		if isBool {
			return v, nil
		}
		return f != 0, nil
	case pb.WireType_STRING:
		return fmt.Sprint(v), nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return f, nil
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
		return u, nil
	case pb.WireType_INT8, pb.WireType_INT16, pb.WireType_INT32, pb.WireType_INT64:
		return i, nil
	}
	return nil, fmt.Errorf("a number is not read as %s", wireName(w))
}

func number(v any) (f float64, i int64, u uint64, isBool bool, err error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, 1, 1, true, nil
		}
		return 0, 0, 0, true, nil
	case int64:
		return float64(x), x, uint64(max(x, 0)), false, nil
	case uint64:
		return float64(x), int64(min(x, math.MaxInt64)), x, false, nil
	case position:
		return float64(x), int64(x), uint64(x), false, nil
	case float64:
		return x, int64(math.Round(x)), uint64(math.Max(0, math.Round(x))), false, nil
	}
	return 0, 0, 0, false, fmt.Errorf("%v (%T) is not a number", v, v)
}

func wireName(w pb.WireType) string { return strings.ToLower(w.String()) }

// pointValue: a read value as the point's pb.Value with the quality and time given.
func pointValue(it *pb.Item, v any, q uint32, ts time.Time) *pb.Value {
	tsMs := ts.UnixMilli()
	if ts.IsZero() {
		tsMs = time.Now().UnixMilli()
	}
	x, err := asWire(v, it.GetWireType())
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, tsMs)
	}
	out := drv.ToValue(it.GetItemId(), x, tsMs)
	if it.GetWireType() == pb.WireType_JSON { // a json point is JSON, a number or a text in it too
		raw, err := json.Marshal(x)
		if err != nil {
			return drv.Bad(it.GetItemId(), drv.QualityBad, tsMs)
		}
		out.V = &pb.Value_Json{Json: string(raw)}
	}
	if out.GetQuality() == drv.QualityGood {
		out.Quality = q
	}
	return out
}

// mmsValue: a value written to a point as an MMS value of the type the server declares.
func mmsValue(v any, ts *mms.TypeSpec) (*mms.Value, error) {
	if ts == nil {
		return nil, errors.New("the server did not say the point's type")
	}
	switch ts.Type {
	case mms.ValueTypeStructure:
		return structValue(v, ts)
	case mms.ValueTypeArray:
		list, ok := v.([]any)
		if !ok || ts.Element == nil {
			return nil, errors.New("an array is written as a JSON list")
		}
		els := make([]*mms.Value, len(list))
		for i, e := range list {
			m, err := mmsValue(e, ts.Element)
			if err != nil {
				return nil, fmt.Errorf("element %d: %w", i, err)
			}
			els[i] = m
		}
		return mms.NewArray(els), nil
	case mms.ValueTypeVisibleString, mms.ValueTypeMmsString:
		s, ok := v.(string)
		if !ok {
			s = fmt.Sprint(v)
		}
		if ts.Type == mms.ValueTypeMmsString {
			return mms.NewMmsString(s), nil
		}
		return mms.NewVisibleString(s), nil
	case mms.ValueTypeOctetString:
		switch x := v.(type) {
		case []byte:
			return mms.NewOctetString(x), nil
		case string:
			b, err := hex.DecodeString(strings.TrimSpace(x))
			if err != nil {
				return nil, errors.New("an octet string is written as bytes or hex text")
			}
			return mms.NewOctetString(b), nil
		}
		return nil, errors.New("an octet string is written as bytes or hex text")
	case mms.ValueTypeUTCTime, mms.ValueTypeBinaryTime, mms.ValueTypeGeneralizedTime:
		t, err := timeOf(v)
		if err != nil {
			return nil, err
		}
		switch ts.Type {
		case mms.ValueTypeUTCTime:
			return iec.EncodeTimestamp(iec.Timestamp{Time: t, Quality: iec.SystemClock{}.Quality()}), nil
		case mms.ValueTypeBinaryTime:
			return mms.NewBinaryTime(t.UnixMilli()), nil
		}
		return mms.NewGeneralizedTime(t), nil
	}
	if s, ok := v.(string); ok && ts.Type == mms.ValueTypeBitString && strings.Trim(s, "01") == "" && len(s) > 0 {

		bits := make([]byte, (len(s)+7)/8)
		for i, c := range s {
			if c == '1' {
				bits[i/8] |= 0x80 >> (i % 8)
			}
		}
		return mms.NewBitStringWithLength(bits, len(s)), nil
	}
	f, i, u, isBool, err := number(v)
	if err != nil {
		return nil, err
	}
	switch ts.Type {
	case mms.ValueTypeBoolean:
		return mms.NewBoolean(f != 0 || (isBool && i != 0)), nil
	case mms.ValueTypeInteger:
		if f != math.Trunc(f) {
			return nil, fmt.Errorf("%v is not a whole number", v)
		}
		if ts.Size > 0 && ts.Size < 64 && (i < -(1<<(ts.Size-1)) || i >= 1<<(ts.Size-1)) {
			return nil, fmt.Errorf("%v does not fit a %d-bit integer", v, ts.Size)
		}
		return mms.NewInteger(i), nil
	case mms.ValueTypeUnsigned:
		if f < 0 || f != math.Trunc(f) {
			return nil, fmt.Errorf("%v is not a whole number of 0 or more", v)
		}
		if ts.Size > 0 && ts.Size < 64 && u >= 1<<ts.Size {
			return nil, fmt.Errorf("%v does not fit a %d-bit unsigned integer", v, ts.Size)
		}
		return mms.NewUnsigned(u), nil
	case mms.ValueTypeFloat, mms.ValueTypeReal:
		if ts.FormatWidth == 64 {
			return mms.NewFloat(f), nil
		}
		return mms.NewFloat(float64(float32(f))), nil
	case mms.ValueTypeBitString:
		n := ts.Size
		if n < 0 {
			n = -n
		}
		if n == 0 || n > 64 {
			return nil, errors.New("this bit string is written as a text of 0s and 1s")
		}
		if isBool && n == 2 { // a double point (Dbpos): true is on (10), false off (01)
			u = 1 + u
		}
		if f < 0 || f != math.Trunc(f) || (n < 64 && u >= 1<<n) {
			return nil, fmt.Errorf("%v does not fit a bit string of %d bits", v, n)
		}
		return mms.NewBitStringWithLength(bitsOf(u, n), n), nil
	case mms.ValueTypeBCD:
		return mms.NewBCD(i), nil
	}
	return nil, fmt.Errorf("a value of MMS type %s is not written by the gateway", ts.Type)
}

// structValue: a JSON object (by member name) or list (in order) as a structure of the type given.
func structValue(v any, ts *mms.TypeSpec) (*mms.Value, error) {
	els := make([]*mms.Value, len(ts.Elements))
	switch x := v.(type) {
	case map[string]any:
		for i, e := range ts.Elements {
			m, ok := x[e.Name]
			if !ok {
				return nil, fmt.Errorf("member %q is missing (a structure is written whole)", e.Name)
			}
			t := e.Type
			mv, err := mmsValue(m, &t)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name, err)
			}
			els[i] = mv
		}
	case []any:
		if len(x) != len(ts.Elements) {
			return nil, fmt.Errorf("the structure has %d members, not %d", len(ts.Elements), len(x))
		}
		for i, e := range ts.Elements {
			t := e.Type
			mv, err := mmsValue(x[i], &t)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name, err)
			}
			els[i] = mv
		}
	default:
		return nil, errors.New("a structure is written as a JSON object of its members")
	}
	return mms.NewStructure(els), nil
}

func timeOf(v any) (time.Time, error) {
	switch x := v.(type) {
	case time.Time:
		return x, nil
	case string:
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(x))
		if err != nil {
			return time.Time{}, errors.New("a time is written as RFC 3339 text (2026-01-02T03:04:05Z)")
		}
		return t, nil
	}
	f, _, _, _, err := number(v)
	if err != nil {
		return time.Time{}, errors.New("a time is written as RFC 3339 text or milliseconds since 1970")
	}
	return time.UnixMilli(int64(f)).UTC(), nil
}
