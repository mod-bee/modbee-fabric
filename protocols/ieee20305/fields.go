// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode"
)

// The elements of an IEEE 2030.5 resource by their XML names (opModExpLimW, setMaxW, genConnectStatus), read as plain
// values and written from them. A power, a voltage or a current is its value times ten to its multiplier (in W, V, A);
// a percentage is in per cent (the wire holds hundredths); a power factor is its displacement; a status is its value;
// a curve is its link; a flag is a bool. Elements of an extension (CSIP-AUS) are read alike.

// xmlName is an element's name as the schema writes it: the Go field name with its first letter lower case.
func xmlName(field string) string {
	r := []rune(field)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// skip: fields that are no element of the resource's own (revision markers, extensions, links of the resource).
func skip(f reflect.StructField) bool {
	return !f.IsExported() || strings.HasSuffix(f.Name, "R2_3") || f.Name == "Extensions" || f.Name == "Href" || f.Name == "XMLName"
}

// fieldsOf lists the element names of a resource type, those of embedded types included.
func fieldsOf(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			out = append(out, fieldsOf(f.Type)...)
			continue
		}
		if !skip(f) {
			out = append(out, xmlName(f.Name))
		}
	}
	return out
}

// field finds an element of v (a struct) by its XML name, through embedded structs.
func field(v reflect.Value, name string) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			if x, ok := field(v.Field(i), name); ok {
				return x, true
			}
			continue
		}
		if !skip(f) && xmlName(f.Name) == name {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}

// get reads an element as a plain value; false when the resource does not set it.
func get(doc any, name string) (any, bool) {
	if doc == nil {
		return nil, false
	}
	f, ok := field(reflect.ValueOf(doc), name)
	if !ok {
		return nil, false
	}
	return plain(f)
}

func percent(t reflect.Type) bool { return strings.Contains(t.Name(), "PerCent") }

// plain is an element's value as a point reads it.
func plain(v reflect.Value) (any, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool(), true
	case reflect.String:
		return v.String(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if percent(v.Type()) {
			return float64(v.Int()) / 100, true
		}
		return float64(v.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if percent(v.Type()) {
			return float64(v.Uint()) / 100, true
		}
		return float64(v.Uint()), true
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return strings.ToUpper(hex.EncodeToString(v.Bytes())), true
		}
	case reflect.Struct:
		mult, hasMult := field(v, "multiplier")
		if val, ok := field(v, "value"); ok && hasMult {
			n, _ := plain(val)
			m, _ := plain(mult)
			x, _ := n.(float64)
			e, _ := m.(float64)
			return x * math.Pow10(int(e)), true
		}
		if d, ok := field(v, "displacement"); ok && hasMult {
			n, _ := plain(d)
			m, _ := plain(mult)
			x, _ := n.(float64)
			e, _ := m.(float64)
			return x * math.Pow10(int(e)), true
		}
		if val, ok := field(v, "value"); ok {
			if percent(v.Type()) && val.Kind() != reflect.Struct {
				n, _ := plain(val)
				if x, ok := n.(float64); ok && !percent(val.Type()) {
					return x / 100, true
				}
				return n, true
			}
			return plain(val)
		}
		if h := v.FieldByName("Href"); h.IsValid() && h.Kind() == reflect.String {
			return h.String(), true
		}
		out := map[string]any{}
		for _, name := range fieldsOf(v.Type()) {
			f, _ := field(v, name)
			if x, ok := plain(f); ok {
				out[name] = x
			}
		}
		return out, true
	}
	return nil, false
}

// intRange is the range a whole-number kind holds.
func intRange(k reflect.Kind) (float64, float64) {
	switch k {
	case reflect.Int8:
		return math.MinInt8, math.MaxInt8
	case reflect.Int16:
		return math.MinInt16, math.MaxInt16
	case reflect.Int32:
		return math.MinInt32, math.MaxInt32
	case reflect.Uint8:
		return 0, math.MaxUint8
	case reflect.Uint16:
		return 0, math.MaxUint16
	case reflect.Uint32:
		return 0, math.MaxUint32
	case reflect.Uint, reflect.Uint64:
		return 0, 1 << 53
	}
	return -(1 << 53), 1 << 53
}

// setNumber puts x into a whole-number or float element, or says why not.
func setNumber(v reflect.Value, x float64) error {
	if percent(v.Type()) {
		x *= 100
	}
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		v.SetFloat(x)
		return nil
	case reflect.Bool:
		v.SetBool(x != 0)
		return nil
	}
	lo, hi := intRange(v.Kind())
	r := math.Round(x)
	if r < lo || r > hi {
		return fmt.Errorf("%v is out of range (%v to %v)", x, lo, hi)
	}
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(r))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(r))
	default:
		return fmt.Errorf("not a number element (%s)", v.Type())
	}
	return nil
}

// setScaled puts x into a value and a power-of-ten multiplier: the smallest multiplier from -3 up whose value fits.
func setScaled(val, mult reflect.Value, x float64) error {
	lo, hi := intRange(val.Kind())
	for m := -3; m <= 9; m++ {
		r := math.Round(x / math.Pow10(m))
		if r >= lo && r <= hi {
			mult.SetInt(int64(m))
			return setNumber(val, r)
		}
	}
	return fmt.Errorf("%v is too large for the element", x)
}

// set writes a plain value (a number, a bool, text) into the element of doc (a pointer to a struct); a status gets the
// time now with it.
func set(doc any, name string, x any, now time.Time) error {
	f, ok := field(reflect.ValueOf(doc), name)
	if !ok {
		return fmt.Errorf("the resource has no element %s", name)
	}
	if f.Kind() == reflect.Pointer {
		f.Set(reflect.New(f.Type().Elem()))
		f = f.Elem()
	}
	switch f.Kind() {
	case reflect.Struct:
		mult, hasMult := field(f, "multiplier")
		if val, ok := field(f, "value"); ok && hasMult {
			n, err := number(x)
			if err != nil {
				return err
			}
			return setScaled(val, mult, n)
		}
		if d, ok := field(f, "displacement"); ok && hasMult {
			n, err := number(x)
			if err != nil {
				return err
			}
			return setScaled(d, mult, n)
		}
		if val, ok := field(f, "value"); ok {
			if at, ok := field(f, "dateTime"); ok {
				at.SetInt(now.Unix())
			}
			return setPlain(val, x)
		}
		return fmt.Errorf("%s is not a value the gateway writes (%s)", name, f.Type().Name())
	default:
		return setPlain(f, x)
	}
}

func setPlain(f reflect.Value, x any) error {
	if f.Kind() == reflect.Pointer {
		f.Set(reflect.New(f.Type().Elem()))
		f = f.Elem()
	}
	switch f.Kind() {
	case reflect.String:
		f.SetString(fmt.Sprint(x))
		return nil
	case reflect.Bool:
		b, ok := x.(bool)
		if !ok {
			n, err := number(x)
			if err != nil {
				return err
			}
			b = n != 0
		}
		f.SetBool(b)
		return nil
	case reflect.Slice:
		if f.Type().Elem().Kind() == reflect.Uint8 {
			n, err := number(x)
			if err != nil {
				return err
			}
			size := 1
			if f.Len() > 0 {
				size = f.Len()
			}
			for n >= math.Pow(256, float64(size)) {
				size++
			}
			b := make([]byte, size)
			u := uint64(n)
			for i := size - 1; i >= 0; i-- {
				b[i] = byte(u)
				u >>= 8
			}
			f.SetBytes(b)
			return nil
		}
	}
	n, err := number(x)
	if err != nil {
		return err
	}
	return setNumber(f, n)
}

func number(x any) (float64, error) {
	switch n := x.(type) {
	case float64:
		return n, nil
	case float32:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case int32:
		return float64(n), nil
	case int:
		return float64(n), nil
	case uint64:
		return float64(n), nil
	case bool:
		if n {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%v is not a number", x)
}
