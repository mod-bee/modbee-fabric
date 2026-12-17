// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf16"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// kind is how a point's bytes are read: the wire type's big-endian number, a bool, bytes, or one of S7's own types
// (s7Types; kBCD is a counter's three BCD digits).
type kind int

const (
	kNumber kind = iota
	kBool
	kBytes
	kString
	kWString
	kChar
	kWChar
	kS5Time
	kTime
	kLTime
	kDate
	kTOD
	kLTOD
	kDT
	kDTL
	kLDT
	kBCD
)

// format: how one element of a point is read and how many bytes it takes.
type format struct {
	k     kind
	width int
}

// s7Types: the S7 types a point's `s7Type` option names, beyond the wire type's own reading.
var s7Types = map[string]kind{
	"STRING": kString, "WSTRING": kWString, "CHAR": kChar, "WCHAR": kWChar, "S5TIME": kS5Time, "TIME": kTime,
	"LTIME": kLTime, "DATE": kDate, "TIME_OF_DAY": kTOD, "LTIME_OF_DAY": kLTOD, "DATE_AND_TIME": kDT, "DTL": kDTL, "LDT": kLDT,
}

func s7TypeOf(it *pb.Item) (string, error) {
	raw := strings.TrimSpace(it.GetOptionsJson())
	if raw == "" || raw == "{}" {
		return "", nil
	}
	var o struct {
		S7Type string `json:"s7Type"`
	}
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return "", fmt.Errorf("the point's options: %w", err)
	}
	t := strings.ToUpper(strings.TrimSpace(o.S7Type))
	if t == "AUTO" {
		t = ""
	}
	if _, ok := s7Types[t]; t != "" && !ok {
		return "", fmt.Errorf("%q is not an S7 type", o.S7Type)
	}
	return t, nil
}

func numeric(w pb.WireType) bool {
	return drv.Size(w) > 0 && w != pb.WireType_BOOL && w != pb.WireType_DATETIME
}

func textual(w pb.WireType) bool { return w == pb.WireType_DATETIME || w == pb.WireType_STRING }

// formatOf: how a point at an address is read.
func formatOf(it *pb.Item, a Address) (format, error) {
	w := it.GetWireType()
	t, err := s7TypeOf(it)
	if err != nil {
		return format{}, err
	}
	n := int(it.GetStringLength())
	switch {
	case a.Area == "T":
		if (t != "" && t != "S5TIME") || !numeric(w) {
			return format{}, fmt.Errorf("a timer reads as an S5TIME number (milliseconds)")
		}
		return format{kS5Time, 2}, nil
	case a.Area == "C":
		if t != "" || !numeric(w) {
			return format{}, fmt.Errorf("a counter reads as a number (0 to 999)")
		}
		return format{kBCD, 2}, nil
	case w == pb.WireType_BOOL:
		if t != "" {
			return format{}, fmt.Errorf("an S7 type does not apply to a bool point")
		}
		if a.Bit < 0 && it.GetBitIndex() < 0 {
			return format{}, fmt.Errorf("a bool point needs a bit address (%%DB1.DBX0.3, %%M0.1)")
		}
		if drv.Count(it) > 1 {
			return format{}, fmt.Errorf("read a run of bits as bytes or a word")
		}
		return format{kBool, 1}, nil
	}
	k, ok := s7Types[t]
	if !ok { // the wire type's own reading
		switch w {
		case pb.WireType_STRING:
			k = kString
		case pb.WireType_DATETIME:
			k = kDT
		case pb.WireType_BYTES:
			if n == 0 {
				return format{}, fmt.Errorf("a bytes point needs its length")
			}
			return format{kBytes, n}, nil
		default:
			if !numeric(w) {
				return format{}, fmt.Errorf("an S7 address does not read as %s", w)
			}
			return format{kNumber, drv.Size(w)}, nil
		}
	}
	switch k {
	case kString:
		if w != pb.WireType_STRING || n == 0 || n > 254 {
			return format{}, fmt.Errorf("an S7 STRING point is text with its declared length, 1 to 254")
		}
		return format{k, 2 + n}, nil
	case kWString:
		if w != pb.WireType_STRING || n == 0 || n > 16382 {
			return format{}, fmt.Errorf("a WSTRING point is text with its declared length, 1 to 16382")
		}
		return format{k, 4 + 2*n}, nil
	case kChar, kWChar:
		if w != pb.WireType_STRING {
			return format{}, fmt.Errorf("a CHAR or WCHAR point is text")
		}
		per := map[kind]int{kChar: 1, kWChar: 2}[k]
		return format{k, per * max(n, 1)}, nil
	case kS5Time, kTime, kLTime:
		if !numeric(w) {
			return format{}, fmt.Errorf("an S7 duration reads as a number (milliseconds; LTIME nanoseconds)")
		}
		return format{k, map[kind]int{kS5Time: 2, kTime: 4, kLTime: 8}[k]}, nil
	case kTOD, kLTOD:
		if !textual(w) && !numeric(w) {
			return format{}, fmt.Errorf("a time of day reads as text or as a number since midnight")
		}
		return format{k, map[kind]int{kTOD: 4, kLTOD: 8}[k]}, nil
	}
	if !textual(w) {
		return format{}, fmt.Errorf("an S7 date reads as a date/time or as text")
	}
	return format{k, map[kind]int{kDate: 2, kDT: 8, kDTL: 12, kLDT: 8}[k]}, nil
}

// asWire returns an integer reading as the wire type's kind of number.
func asWire(w pb.WireType, i int64) any {
	switch w {
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return float64(i)
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
		if i >= 0 {
			return uint64(i)
		}
	}
	return i
}

func bcd(b byte) int { return int(b>>4)*10 + int(b&0x0f) }

func toBCD(n int) byte { return byte(n/10%10<<4 | n%10) }

var dateEpoch = time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	isoDateTime = "2006-01-02T15:04:05.000"
	isoNano     = "2006-01-02T15:04:05.000000000"
)

// s5Bases: the S5TIME time bases, in milliseconds.
var s5Bases = [4]int64{10, 100, 1000, 10000}

// decodeElem reads one element.
func decodeElem(f format, w pb.WireType, b []byte, bit int) (any, error) {
	switch f.k {
	case kBool:
		return (b[0]>>uint(bit))&1 == 1, nil
	case kBytes:
		return append([]byte{}, b...), nil
	case kString:
		return string(b[2 : 2+min(int(b[1]), len(b)-2)]), nil
	case kWString:
		cur := min(int(binary.BigEndian.Uint16(b[2:4])), (len(b)-4)/2)
		return utf16Text(b[4 : 4+2*cur]), nil
	case kChar:
		return strings.TrimRight(string(b), "\x00"), nil
	case kWChar:
		return strings.TrimRight(utf16Text(b), "\x00"), nil
	case kS5Time:
		v := int64(bcd(b[0]&0x0f))*100 + int64(bcd(b[1]))
		return asWire(w, v*s5Bases[b[0]>>4&0x03]), nil
	case kBCD:
		return asWire(w, int64(bcd(b[0]&0x0f))*100+int64(bcd(b[1]))), nil
	case kTime:
		return asWire(w, int64(int32(binary.BigEndian.Uint32(b)))), nil
	case kLTime:
		return asWire(w, int64(binary.BigEndian.Uint64(b))), nil
	case kDate:
		return dateEpoch.AddDate(0, 0, int(binary.BigEndian.Uint16(b))).Format("2006-01-02"), nil
	case kTOD, kLTOD:
		ns := int64(binary.BigEndian.Uint32(b)) * int64(time.Millisecond)
		if f.k == kLTOD {
			ns = int64(binary.BigEndian.Uint64(b))
		}
		if ns < 0 || ns >= int64(24*time.Hour) {
			return nil, fmt.Errorf("not a time of day")
		}
		if numeric(w) {
			return asWire(w, ns/int64(map[kind]time.Duration{kTOD: time.Millisecond, kLTOD: 1}[f.k])), nil
		}
		layout := "15:04:05.000"
		if f.k == kLTOD {
			layout = "15:04:05.000000000"
		}
		return time.Unix(0, ns).UTC().Format(layout), nil
	case kDT:
		return dateAndTime(b)
	case kDTL:
		y, mo, d := int(binary.BigEndian.Uint16(b[0:2])), int(b[2]), int(b[3])
		h, mi, s, ns := int(b[5]), int(b[6]), int(b[7]), int(binary.BigEndian.Uint32(b[8:12]))
		if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 59 || ns > 999999999 {
			return nil, fmt.Errorf("not a DTL")
		}
		return time.Date(y, time.Month(mo), d, h, mi, s, ns, time.UTC).Format(isoNano), nil
	case kLDT:
		return time.Unix(0, int64(binary.BigEndian.Uint64(b))).UTC().Format(isoNano), nil
	}
	return drv.DecodeBE(w, b)
}

func utf16Text(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

// dateAndTime reads an S7 DATE_AND_TIME (BCD: year, month, day, hour, minute, second, ms) as ISO 8601 text — the
// PLC's local time, which carries no zone.
func dateAndTime(b []byte) (string, error) {
	y := bcd(b[0])
	if y < 90 {
		y += 2000
	} else {
		y += 1900
	}
	mo, d, h, mi, s := bcd(b[1]), bcd(b[2]), bcd(b[3]), bcd(b[4]), bcd(b[5])
	ms := bcd(b[6])*10 + int(b[7]>>4)
	if mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || s > 59 {
		return "", fmt.Errorf("not a DATE_AND_TIME")
	}
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d.%03d", y, mo, d, h, mi, s, ms), nil
}

// wallTime reads a written date/time as the PLC's wall clock: ISO text without a zone as written, text with a zone
// or a number (Unix milliseconds) in the gateway's local time.
func wallTime(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		for _, l := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
			if t, err := time.Parse(l, s); err == nil {
				return t, nil
			}
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("%q is not a date and time (2026-10-26T08:30:15)", s)
		}
		return wall(t.Local()), nil
	case int64, uint64, float64:
		ms, err := intOf(v)
		if err != nil {
			return time.Time{}, err
		}
		return wall(time.UnixMilli(ms).Local()), nil
	}
	return time.Time{}, fmt.Errorf("a date/time point takes ISO text or Unix milliseconds")
}

func wall(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// timeOfDay reads a written time of day ("08:30:15.250", or a date and time's clock) as nanoseconds since midnight.
func timeOfDay(v any, unit time.Duration) (int64, error) {
	if s, ok := v.(string); ok {
		for _, l := range []string{"15:04:05.999999999", "15:04"} {
			if t, err := time.Parse(l, strings.TrimSpace(s)); err == nil {
				return int64(t.Sub(time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC))), nil
			}
		}
		t, err := wallTime(s)
		if err != nil {
			return 0, err
		}
		return int64(t.Sub(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))), nil
	}
	n, err := intOf(v)
	if err != nil || n < 0 || time.Duration(n)*unit >= 24*time.Hour {
		return 0, fmt.Errorf("a time of day is text (08:30:15) or a number since midnight")
	}
	return n * int64(unit), nil
}

func intOf(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case uint64:
		if x > math.MaxInt64 {
			return 0, fmt.Errorf("%d is out of range", x)
		}
		return int64(x), nil
	case float64:
		if x != math.Trunc(x) || math.Abs(x) > 1<<62 {
			return 0, fmt.Errorf("%v is not a whole number", x)
		}
		return int64(x), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

func utf16Bytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.BigEndian.PutUint16(b[2*i:], c)
	}
	return b
}

// encodeElem writes one element (it.GetStringLength() is a text point's declared length).
func encodeElem(f format, it *pb.Item, v any) ([]byte, error) {
	w := it.GetWireType()
	n := int(it.GetStringLength())
	b := make([]byte, f.width)
	switch f.k {
	case kString, kWString, kChar, kWChar:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("the point holds text")
		}
		switch f.k {
		case kString:
			if len(s) > n {
				return nil, fmt.Errorf("the point holds text of up to %d characters", n)
			}
			b[0], b[1] = byte(n), byte(len(s))
			copy(b[2:], s)
		case kWString:
			u := utf16Bytes(s)
			if len(u)/2 > n {
				return nil, fmt.Errorf("the point holds text of up to %d characters", n)
			}
			binary.BigEndian.PutUint16(b[0:2], uint16(n))
			binary.BigEndian.PutUint16(b[2:4], uint16(len(u)/2))
			copy(b[4:], u)
		case kChar:
			if len(s) > f.width {
				return nil, fmt.Errorf("the point holds %d characters", f.width)
			}
			copy(b, s)
		default:
			u := utf16Bytes(s)
			if len(u) > f.width {
				return nil, fmt.Errorf("the point holds %d characters", f.width/2)
			}
			copy(b, u)
		}
		return b, nil
	case kBytes:
		raw, ok := v.([]byte)
		if !ok || len(raw) != f.width {
			return nil, fmt.Errorf("the point takes %d bytes", f.width)
		}
		return raw, nil
	case kS5Time, kBCD:
		x, err := intOf(v)
		if err != nil {
			return nil, err
		}
		base := 0
		if f.k == kS5Time {
			if x < 0 || x > 9990000 {
				return nil, fmt.Errorf("an S5TIME is 0 to 9,990,000 ms")
			}
			for base < 3 && x/s5Bases[base] > 999 { // the finest base that holds it
				base++
			}
			x /= s5Bases[base]
		} else if x < 0 || x > 999 {
			return nil, fmt.Errorf("a counter is 0 to 999")
		}
		b[0], b[1] = byte(base<<4)|toBCD(int(x/100)), toBCD(int(x%100))
		return b, nil
	case kTime:
		x, err := intOf(v)
		if err != nil || x < math.MinInt32 || x > math.MaxInt32 {
			return nil, fmt.Errorf("a TIME is a number of milliseconds within ±24 days")
		}
		binary.BigEndian.PutUint32(b, uint32(int32(x)))
		return b, nil
	case kLTime:
		x, err := intOf(v)
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint64(b, uint64(x))
		return b, nil
	case kTOD, kLTOD:
		unit := map[kind]time.Duration{kTOD: time.Millisecond, kLTOD: 1}[f.k]
		ns, err := timeOfDay(v, unit)
		if err != nil {
			return nil, err
		}
		if f.k == kTOD {
			binary.BigEndian.PutUint32(b, uint32(ns/int64(time.Millisecond)))
		} else {
			binary.BigEndian.PutUint64(b, uint64(ns))
		}
		return b, nil
	case kDate, kDT, kDTL, kLDT:
		t, err := wallTime(v)
		if err != nil {
			return nil, err
		}
		return encodeDate(f.k, t, b)
	}
	return drv.EncodeBE(w, v)
}

func encodeDate(k kind, t time.Time, b []byte) ([]byte, error) {
	switch k {
	case kDate:
		days := int(t.Sub(dateEpoch).Hours() / 24)
		if t.Before(dateEpoch) || days > math.MaxUint16 {
			return nil, fmt.Errorf("a DATE is 1990-01-01 to 2168-12-31")
		}
		binary.BigEndian.PutUint16(b, uint16(days))
	case kDT:
		if t.Year() < 1990 || t.Year() > 2089 {
			return nil, fmt.Errorf("a DATE_AND_TIME is 1990 to 2089")
		}
		ms := t.Nanosecond() / int(time.Millisecond)
		b[0], b[1], b[2], b[3] = toBCD(t.Year()%100), toBCD(int(t.Month())), toBCD(t.Day()), toBCD(t.Hour())
		b[4], b[5], b[6] = toBCD(t.Minute()), toBCD(t.Second()), toBCD(ms/10)
		b[7] = byte(ms%10)<<4 | byte(t.Weekday()+1)
	case kDTL:
		if t.Year() < 1970 || t.Year() > 2554 {
			return nil, fmt.Errorf("a DTL is 1970 to 2554")
		}
		binary.BigEndian.PutUint16(b[0:2], uint16(t.Year()))
		b[2], b[3], b[4], b[5], b[6], b[7] = byte(t.Month()), byte(t.Day()), byte(t.Weekday()+1), byte(t.Hour()), byte(t.Minute()), byte(t.Second())
		binary.BigEndian.PutUint32(b[8:12], uint32(t.Nanosecond()))
	case kLDT:
		binary.BigEndian.PutUint64(b, uint64(t.UnixNano()))
	}
	return b, nil
}
