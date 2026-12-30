// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/otfabric/go-ads/adscodec"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// value is a variable's octets as the point reads them.
func (c *conn) value(ctx context.Context, p point, s adscodec.Symbol, b []byte) (any, error) {
	if p.wire == pb.WireType_BYTES {
		if p.count > len(b) {
			return nil, fmt.Errorf("%s has %d octets", p.name, len(b))
		}
		if p.count > 1 {
			b = b[:p.count]
		}
		return slices.Clone(b), nil
	}
	typ := referred(s)
	if dims, of, ok := bounds(typ); ok {
		n := elementsOf(dims)
		if n == 0 || len(b)%n != 0 {
			return nil, fmt.Errorf("%s: %d octets for %d elements", p.name, len(b), n)
		}
		if p.count > n {
			return nil, fmt.Errorf("%s has %d elements", p.name, n)
		}
		if p.count == 1 && p.wire != pb.WireType_JSON {
			return nil, fmt.Errorf("%s is an array of %d", p.name, n)
		}
		if el := elementary(of, s.DataType, len(b)/n); el != "" && !(p.wire == pb.WireType_STRING && !isText(el) && !isDated(el)) && !coded(el, b) {
			return c.list(p, dims, el, b)
		}
	} else if el := elementary(typ, s.DataType, len(b)); el != "" && !(p.wire == pb.WireType_STRING && !isText(el) && !isDated(el)) && !coded(el, b) {
		v, err := adscodec.DecodeValue(el, b)
		if err != nil {
			return nil, err
		}
		if p.wire == pb.WireType_JSON {
			return plain(v), nil
		}
		return asWire(v, el, p.wire)
	}
	return c.described(ctx, p, s, b)
}

// referred is a variable's type; of a reference, the type of what it refers to, whose octets the PLC gives.
func referred(s adscodec.Symbol) string {
	if up := strings.ToUpper(s.Type); strings.HasPrefix(up, "REFERENCE TO ") {
		return strings.TrimSpace(s.Type[len("REFERENCE TO "):])
	}
	return s.Type
}

func isText(typ string) bool {
	up := strings.ToUpper(typ)
	return strings.HasPrefix(up, "STRING") || strings.HasPrefix(up, "WSTRING")
}

func isDated(typ string) bool {
	up := strings.ToUpper(typ)
	return isDay(typ) || isTimeOfDay(typ) || strings.Contains(up, "DATE_AND_TIME") || up == "DT" || up == "LDT"
}

// coded: a text with letters beyond ASCII, which the PLC may keep in one of two codes: its type table says which.
func coded(typ string, b []byte) bool {
	if !strings.HasPrefix(strings.ToUpper(typ), "STRING") {
		return false
	}
	for _, x := range b {
		if x == 0 {
			return false
		}
		if x >= 0x80 {
			return true
		}
	}
	return false
}

// list is an array of an elementary type: the first p.count of it, or all of it with a list for each dimension.
func (c *conn) list(p point, dims []adscodec.Dimension, el string, b []byte) (any, error) {
	n := elementsOf(dims)
	size := len(b) / n
	if p.count > 1 {
		n = p.count
	}
	out := make([]any, n)
	for i := range out {
		v, err := adscodec.DecodeValue(el, b[i*size:(i+1)*size])
		if err != nil {
			return nil, err
		}
		if p.wire == pb.WireType_JSON {
			out[i] = plain(v)
			continue
		}
		if out[i], err = asWire(v, el, p.wire); err != nil {
			return nil, err
		}
	}
	if p.count > 1 {
		return out, nil
	}
	return nested(out, dims), nil
}

func nested(list []any, dims []adscodec.Dimension) []any {
	if len(dims) < 2 {
		return list
	}
	each := len(list) / int(dims[0].Length)
	out := make([]any, dims[0].Length)
	for i := range out {
		out[i] = nested(list[i*each:(i+1)*each], dims[1:])
	}
	return out
}

// described is a value only the PLC's type table takes apart: a structure, an enumeration's name, an array of them.
func (c *conn) described(ctx context.Context, p point, s adscodec.Symbol, b []byte) (any, error) {
	t, err := c.table(ctx)
	if err != nil {
		return nil, err
	}
	typ := referred(s)
	named := func(of string, v any) (any, error) {
		if p.wire != pb.WireType_STRING {
			return asWire(v, of, p.wire)
		}
		if name, ok := t.EnumName(of, v); ok {
			return name, nil
		}
		switch v.(type) {
		case string:
			return v, nil
		case int64, uint64:
			return fmt.Sprint(v), nil // a value the enumeration has no name for
		}
		return asWire(v, of, p.wire)
	}
	s.Type = typ
	v, err := t.Table().DecodeSymbol(s, b)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case []byte:
		return nil, fmt.Errorf("the PLC does not say what a %s is made of", typ)
	case map[string]any:
		if p.wire != pb.WireType_JSON {
			return nil, fmt.Errorf("%s is a structure", p.name)
		}
		return plain(x), nil
	case []any:
		if p.count == 1 {
			if p.wire != pb.WireType_JSON {
				return nil, fmt.Errorf("%s is an array", p.name)
			}
			return plain(x), nil
		}
		_, of, _ := bounds(typ)
		row := flat(x)
		if p.count > len(row) {
			return nil, fmt.Errorf("%s has %d elements", p.name, len(row))
		}
		out := make([]any, p.count)
		for i := range out {
			if p.wire == pb.WireType_JSON {
				out[i] = plain(row[i])
				continue
			}
			if out[i], err = named(of, row[i]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	if p.wire == pb.WireType_JSON {
		return plain(v), nil
	}
	return named(typ, v)
}

var errReadOnly = errors.New("the PLC lets this variable only be read")

// octets are a written value as a variable keeps it. parts are the members of a structure to write one by one
// instead, by their names.
func (c *conn) octets(ctx context.Context, s adscodec.Symbol, v any) (b []byte, parts []adscodec.Part, err error) {
	typ, size := referred(s), int(s.Size)
	if dims, of, ok := bounds(typ); ok {
		list, isList := v.([]any)
		if !isList {
			return nil, nil, fmt.Errorf("%s is an array: write a list", s.Name)
		}
		n := elementsOf(dims)
		row := flat(list)
		if el := elementary(of, s.DataType, size/n); el != "" && !anyText(row, el) {
			if len(row) != n {
				return nil, nil, fmt.Errorf("%s has %d elements, not %d", s.Name, n, len(row))
			}
			for _, e := range row {
				one, err := encode(el, e)
				if err != nil {
					return nil, nil, err
				}
				b = append(b, one...)
			}
			return b, nil, nil
		}
	} else if el := elementary(typ, s.DataType, size); el != "" {
		if text, isText := v.(string); !isText || !anyText([]any{text}, el) {
			b, err = encode(el, v)
			return b, nil, err
		}
	}
	t, err := c.table(ctx)
	if err != nil {
		return nil, nil, err
	}
	s.Type = typ
	switch x := v.(type) {
	case map[string]any, []any:
		parts, err = t.Table().Parts(s, x)
		if err != nil {
			return nil, nil, fmt.Errorf("this does not fit a %s", typ)
		}
		if len(parts) == 0 || len(parts) == 1 && strings.EqualFold(parts[0].Name, s.Name) {
			return nil, nil, fmt.Errorf("this does not fit a %s", typ)
		}
		return nil, parts, nil
	case string:
		if n, ok := enumValue(t.Table(), typ, x); ok {
			v = n
		}
	}
	if b, err = t.Table().EncodeSymbol(s, v); err != nil {
		return nil, nil, fmt.Errorf("%v does not fit a %s", v, typ)
	}
	return b, nil, nil
}

// anyText: a text is written that the elementary type alone does not take: the name of an enumeration's value, or
// letters beyond ASCII, for which the type table says the code.
func anyText(row []any, el string) bool {
	for _, v := range row {
		s, ok := v.(string)
		if !ok {
			continue
		}
		if !isText(el) && !isDated(el) || coded(el, []byte(s)) {
			return true
		}
	}
	return false
}

// enumValue is the value an enumeration has under a name.
func enumValue(t *adscodec.Types, typ, name string) (any, bool) {
	d, ok := t.Lookup(typ)
	if !ok {
		return nil, false
	}
	for _, e := range d.Enum {
		if strings.EqualFold(e.Name, strings.TrimSpace(name)) {
			return e.Value, true
		}
	}
	return nil, false
}
