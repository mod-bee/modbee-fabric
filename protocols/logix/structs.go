// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/binary"
	"fmt"
	"regexp"
	"strings"

	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A structure (a UDT, a TIMER, a module's I/O data) is read whole as JSON of its members, by the controller's tag list
// and the structure templates it holds: members by name, arrays as lists, nested structures as objects, STRINGs as
// text. Written JSON changes the members it names; the rest keep what the controller holds.

// segment is one name of a tag path, with its indexes.
var segment = regexp.MustCompile(`^([^\[]+)(\[[\d,\s]+\])?$`)

// list is the tag list of a scope ("" for the controller's tags, "Program:Main" for a program's), read once.
func (c *conn) list(ctx context.Context, scope string) ([]ablogix.Tag, error) {
	key := strings.ToLower(scope)
	c.mu.Lock()
	tags, ok := c.lists[key]
	c.mu.Unlock()
	if ok {
		return tags, nil
	}
	tags, err := c.tags.ListTags(ctx, scope)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.lists[key] = tags
	c.mu.Unlock()
	return tags, nil
}

// shape is what a tag path holds: its type, and the array dimensions it still has (none for one element).
type shape struct {
	typ  ablogix.SymbolType
	dims []uint32
}

// elements is how many elements the shape holds.
func (s shape) elements() int {
	n := 1
	for _, d := range s.dims {
		n *= int(d)
	}
	return n
}

// shapeOf walks a tag path down the tag list and the templates: the tag, then each member.
func (c *conn) shapeOf(ctx context.Context, path string) (shape, error) {
	scope, rest := "", path
	if m := program.FindStringSubmatch(path); m != nil {
		scope, rest = "Program:"+m[1], path[len(m[0]):]
	}
	var cur shape
	for i, part := range strings.Split(rest, ".") {
		m := segment.FindStringSubmatch(part)
		if m == nil {
			return shape{}, refuse("%q: %q is not a member name", path, part)
		}
		if i == 0 {
			tags, err := c.list(ctx, scope)
			if err != nil {
				return shape{}, err
			}
			found := false
			for _, t := range tags {
				name := t.Name
				if scope != "" {
					name = strings.TrimPrefix(name, scope+".")
				}
				if strings.EqualFold(name, m[1]) {
					cur, found = tagShape(t), true
					break
				}
			}
			if !found {
				return shape{}, refuse("the controller has no tag %s", strings.TrimSuffix(scope+"."+m[1], "."))
			}
		} else {
			if !cur.typ.IsStruct() || len(cur.dims) > 0 {
				return shape{}, refuse("%q: %s has no members", path, strings.Join(strings.Split(rest, ".")[:i], "."))
			}
			t, err := c.tags.Template(ctx, cur.typ.Template())
			if err != nil {
				return shape{}, err
			}
			mem, ok := member(t, m[1])
			if !ok {
				return shape{}, refuse("%q: a %s has no member %s", path, t.Name, m[1])
			}
			cur = shape{typ: mem.Type}
			if n := memberCount(mem); n > 1 || mem.Type.Dims() > 0 {
				cur.dims = []uint32{uint32(n)}
			}
		}
		if m[2] != "" {
			cur.dims = nil
		}
	}
	return cur, nil
}

// tagShape is a tag of the tag list as it reads: the list gives a BOOL array as DWORDs whose dimension counts the bits.
func tagShape(t ablogix.Tag) shape {
	sh := shape{typ: t.Type, dims: dimsOf(t.Dims)}
	if !t.Type.IsStruct() && t.Type.Atomic() == cip.TypeDWORD && len(sh.dims) > 0 {
		sh.typ = ablogix.NewAtomicType(cip.TypeBOOL, len(sh.dims), 0)
	}
	return sh
}

func dimsOf(d [3]uint32) []uint32 {
	var out []uint32
	for _, n := range d {
		if n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// member is a template's member by name (any case), the compiler's hidden ones left out.
func member(t *ablogix.Template, name string) (ablogix.Member, bool) {
	for _, m := range t.Members {
		if !m.Hidden() && strings.EqualFold(m.Name, name) {
			return m, true
		}
	}
	return ablogix.Member{}, false
}

// memberCount is how many elements a member holds (a BOOL member's Info is its bit, not a length).
func memberCount(m ablogix.Member) int {
	if m.Type.Dims() > 0 || (m.Info > 0 && m.Type.Atomic() != cip.TypeBOOL) {
		return int(m.Info)
	}
	return 1
}

// textLike: a structure that is a string (STRING, or a STRING type of another length): LEN and DATA.
func textLike(t *ablogix.Template) (data ablogix.Member, ok bool) {
	var n int
	var length bool
	for _, m := range t.Members {
		if m.Hidden() {
			continue
		}
		n++
		switch {
		case strings.EqualFold(m.Name, "LEN") && m.Type.Atomic() == cip.TypeDINT && !m.Type.IsStruct():
			length = true
		case strings.EqualFold(m.Name, "DATA") && m.Type.Atomic() == cip.TypeSINT && !m.Type.IsStruct():
			data, ok = m, true
		}
	}
	return data, ok && length && n == 2
}

// readJSON reads a point as JSON: a structure (or an array of them) as its members, an atomic tag as its value(s).
func (c *conn) readJSON(ctx context.Context, p point) (any, error) {
	sh, err := c.shapeOf(ctx, p.tag)
	if err != nil {
		return nil, err
	}
	n := wholeArray(sh, p.count)
	v, err := c.tags.Read(ctx, p.tag, n)
	if err != nil {
		return nil, err
	}
	if !sh.typ.IsStruct() {
		return atomicJSON(v, n)
	}
	t, err := c.tags.Template(ctx, sh.typ.Template())
	if err != nil {
		return nil, err
	}
	return c.decodeAll(ctx, t, v.Data, n)
}

// wholeArray is how many elements a JSON point takes: its count, or a whole array when it names one.
func wholeArray(sh shape, count int) int {
	if count == 1 && len(sh.dims) > 0 {
		return sh.elements()
	}
	return count
}

// decodeAll decodes n structures of template t from data.
func (c *conn) decodeAll(ctx context.Context, t *ablogix.Template, data []byte, n int) (any, error) {
	size := int(t.Size)
	out := make([]any, n)
	for i := range out {
		if (i+1)*size > len(data) {
			return nil, problem{fmt.Errorf("%d octets do not hold %d %s", len(data), n, t.Name)}
		}
		v, err := c.decode(ctx, t, data[i*size:(i+1)*size], 0)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	if n == 1 {
		return out[0], nil
	}
	return out, nil
}

// maxNesting bounds how deep structures are followed.
const maxNesting = 32

// decode is one structure of template t as JSON: text for a string type, else an object of its members.
func (c *conn) decode(ctx context.Context, t *ablogix.Template, data []byte, depth int) (any, error) {
	if depth > maxNesting {
		return nil, problem{fmt.Errorf("%s nests structures more than %d deep", t.Name, maxNesting)}
	}
	if dm, ok := textLike(t); ok {
		n := int(binary.LittleEndian.Uint32(data))
		if n < 0 || int(dm.Offset)+n > len(data) || n > memberCount(dm) {
			return nil, problem{fmt.Errorf("a %s of length %d", t.Name, n)}
		}
		return string(data[dm.Offset : int(dm.Offset)+n]), nil
	}
	obj := map[string]any{}
	for _, m := range t.Members {
		if m.Hidden() {
			continue
		}
		n := memberCount(m)
		switch {
		case m.Type.IsStruct():
			sub, err := c.tags.Template(ctx, m.Type.Template())
			if err != nil {
				return nil, err
			}
			end := int(m.Offset) + int(sub.Size)*n
			if end > len(data) {
				return nil, problem{fmt.Errorf("member %s beyond the %s", m.Name, t.Name)}
			}
			vals := make([]any, n)
			for i := range vals {
				at := int(m.Offset) + i*int(sub.Size)
				if vals[i], err = c.decode(ctx, sub, data[at:at+int(sub.Size)], depth+1); err != nil {
					return nil, err
				}
			}
			obj[m.Name] = oneOrList(vals, n, m)
		case m.Type.Atomic() == cip.TypeBOOL && m.Type.Dims() == 0:
			if int(m.Offset) >= len(data) {
				return nil, problem{fmt.Errorf("member %s beyond the %s", m.Name, t.Name)}
			}
			obj[m.Name] = data[m.Offset]>>(m.Info&7)&1 == 1
		default:
			v, err := atomicMember(m, data, n)
			if err != nil {
				return nil, problem{fmt.Errorf("member %s: %w", m.Name, err)}
			}
			obj[m.Name] = v
		}
	}
	return obj, nil
}

// oneOrList is a member's values: a list for an array member, else its one value.
func oneOrList(vals []any, n int, m ablogix.Member) any {
	if n == 1 && m.Type.Dims() == 0 {
		return vals[0]
	}
	return vals
}

// atomicMember is an atomic member's value(s); a BOOL array member is DWORDs, read bit by bit.
func atomicMember(m ablogix.Member, data []byte, n int) (any, error) {
	at, size, words := m.Type.Atomic(), m.Type.Atomic().Size(), n
	if at == cip.TypeBOOL {
		at, size, words = cip.TypeDWORD, 4, (n+31)/32
	}
	if size == 0 || int(m.Offset)+size*words > len(data) {
		return nil, fmt.Errorf("a %s does not fit", at)
	}
	v := ablogix.Value{Type: at, Count: words, Data: data[m.Offset : int(m.Offset)+size*words]}
	vals := make([]any, n)
	for i := range vals {
		var err error
		if m.Type.Atomic() == cip.TypeBOOL {
			vals[i], err = v.Bool(i)
		} else {
			vals[i], err = atomicOne(v, i)
		}
		if err != nil {
			return nil, err
		}
	}
	return oneOrList(vals, n, m), nil
}

// atomicJSON is n elements of an atomic read as JSON.
func atomicJSON(v ablogix.Value, n int) (any, error) {
	vals := make([]any, n)
	for i := range vals {
		x, err := atomicOne(v, i)
		if err != nil {
			return nil, problem{err}
		}
		vals[i] = x
	}
	if n == 1 {
		return vals[0], nil
	}
	return vals, nil
}

// atomicOne is element i of an atomic value as its own kind of number (or bool).
func atomicOne(v ablogix.Value, i int) (any, error) {
	switch {
	case v.Type == cip.TypeBOOL:
		return v.Bool(i)
	case v.Type == cip.TypeREAL || v.Type == cip.TypeLREAL:
		return v.Float(i)
	case v.Type.IsSigned():
		return v.Int(i)
	}
	return v.Uint(i)
}

// writeJSON writes a structure (or an array of them) from JSON of its members: what is read now, with the named
// members changed.
func (c *conn) writeJSON(ctx context.Context, p point, v any) error {
	sh, err := c.shapeOf(ctx, p.tag)
	if err != nil {
		return err
	}
	if !sh.typ.IsStruct() {
		return refuse("%s is not a structure: write it as its own type", p.tag)
	}
	t, err := c.tags.Template(ctx, sh.typ.Template())
	if err != nil {
		return err
	}
	n := wholeArray(sh, p.count)
	cur, err := c.tags.Read(ctx, p.tag, n)
	if err != nil {
		return err
	}
	vals := []any{v}
	if n > 1 {
		l, ok := v.([]any)
		if !ok || len(l) != n {
			return refuse("write a list of %d structures", n)
		}
		vals = l
	}
	size := int(t.Size)
	if len(cur.Data) < size*n {
		return refuse("the controller answered %d octets for %d %s", len(cur.Data), n, t.Name)
	}
	for i, x := range vals {
		if err := c.encode(ctx, t, cur.Data[i*size:(i+1)*size], x, 0); err != nil {
			return err
		}
	}
	return c.tags.Write(ctx, p.tag, cur)
}

// encode changes one structure of template t in data to hold x: text for a string type, else the members x names.
func (c *conn) encode(ctx context.Context, t *ablogix.Template, data []byte, x any, depth int) error {
	if depth > maxNesting {
		return refuse("%s nests structures more than %d deep", t.Name, maxNesting)
	}
	if dm, ok := textLike(t); ok {
		s, ok := x.(string)
		if !ok {
			return refuse("a %s is written as text", t.Name)
		}
		if len(s) > memberCount(dm) || int(dm.Offset)+len(s) > len(data) {
			return refuse("a %s holds %d characters at most", t.Name, memberCount(dm))
		}
		binary.LittleEndian.PutUint32(data, uint32(len(s)))
		copy(data[dm.Offset:], s)
		clear(data[int(dm.Offset)+len(s) : min(int(dm.Offset)+memberCount(dm), len(data))])
		return nil
	}
	obj, ok := x.(map[string]any)
	if !ok {
		return refuse("a %s is written as an object of its members", t.Name)
	}
	for name, val := range obj {
		m, ok := member(t, name)
		if !ok {
			return refuse("a %s has no member %s", t.Name, name)
		}
		if err := c.encodeMember(ctx, t, m, data, val, depth); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) encodeMember(ctx context.Context, t *ablogix.Template, m ablogix.Member, data []byte, val any, depth int) error {
	n := memberCount(m)
	vals := []any{val}
	if n > 1 || m.Type.Dims() > 0 {
		l, ok := val.([]any)
		if !ok || len(l) != n {
			return refuse("%s.%s is written as a list of %d", t.Name, m.Name, n)
		}
		vals = l
	}
	switch {
	case m.Type.IsStruct():
		sub, err := c.tags.Template(ctx, m.Type.Template())
		if err != nil {
			return err
		}
		for i, x := range vals {
			at := int(m.Offset) + i*int(sub.Size)
			if at+int(sub.Size) > len(data) {
				return refuse("member %s beyond the %s", m.Name, t.Name)
			}
			if err := c.encode(ctx, sub, data[at:at+int(sub.Size)], x, depth+1); err != nil {
				return err
			}
		}
	case m.Type.Atomic() == cip.TypeBOOL:
		for i, x := range vals {
			on, err := drv.Truthy(x)
			if err != nil {
				return problem{err}
			}
			at, bit := int(m.Offset), int(m.Info&7)
			if m.Type.Dims() > 0 || n > 1 {
				at, bit = int(m.Offset)+i/8, i%8
			}
			if at >= len(data) {
				return refuse("member %s beyond the %s", m.Name, t.Name)
			}
			if on {
				data[at] |= 1 << bit
			} else {
				data[at] &^= 1 << bit
			}
		}
	default:
		w, ok := wireOf[m.Type.Atomic()]
		if !ok {
			return refuse("member %s is a %s, which is not written here", m.Name, m.Type.Atomic())
		}
		size := m.Type.Atomic().Size()
		for i, x := range vals {
			if _, err := fitted(w, x); err != nil {
				return problem{fmt.Errorf("%s.%s: %w", t.Name, m.Name, err)}
			}
			b, err := encodeLE(w, x)
			if err != nil {
				return problem{err}
			}
			at := int(m.Offset) + i*size
			if at+size > len(data) {
				return refuse("member %s beyond the %s", m.Name, t.Name)
			}
			copy(data[at:], b)
		}
	}
	return nil
}

// wireOf is the wire type an atomic CIP type is written as.
var wireOf = map[cip.DataType]pb.WireType{
	cip.TypeSINT: pb.WireType_INT8, cip.TypeINT: pb.WireType_INT16, cip.TypeDINT: pb.WireType_INT32, cip.TypeLINT: pb.WireType_INT64,
	cip.TypeUSINT: pb.WireType_UINT8, cip.TypeUINT: pb.WireType_UINT16, cip.TypeUDINT: pb.WireType_UINT32, cip.TypeULINT: pb.WireType_UINT64,
	cip.TypeBYTE: pb.WireType_UINT8, cip.TypeWORD: pb.WireType_UINT16, cip.TypeDWORD: pb.WireType_UINT32, cip.TypeLWORD: pb.WireType_UINT64,
	cip.TypeREAL: pb.WireType_FLOAT32, cip.TypeLREAL: pb.WireType_FLOAT64,
}
