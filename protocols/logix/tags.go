// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// readTags reads the tag points idx of items: single elements many to a request (Multiple Service Packets, as many as
// fit), an array, a structure or the DWORDs of a BOOL array with one Read Tag each.
func (c *conn) readTags(ctx context.Context, items []*pb.Item, ps []point, idx []int, out []*pb.Value) error {
	if err := c.learnBoolArrays(ctx, ps, idx); err != nil {
		return err
	}
	var single []int
	var names []string
	for _, i := range idx {
		p := ps[i]
		switch {
		case c.boolArray(p):
			v, err := c.readBools(ctx, p)
			if err != nil && !refused(err) {
				return err
			}
			out[i] = c.result(items[i], v, err)
		case p.wire == pb.WireType_JSON:
			v, err := c.readJSON(ctx, p)
			if err != nil && !refused(err) && !errors.As(err, new(problem)) {
				return err
			}
			out[i] = c.result(items[i], v, err)
		case p.count > 1:
			v, err := c.tags.Read(ctx, p.tag, p.count)
			if err != nil && !refused(err) {
				return err
			}
			out[i] = c.value(items[i], p, v, err)
		default:
			single, names = append(single, i), append(names, p.tag)
		}
	}
	if len(names) == 0 {
		return nil
	}
	res, err := c.tags.ReadMany(ctx, names)
	if err != nil {
		return err
	}
	for k, i := range single {
		if k >= len(res) {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		if ps[i].bit >= 0 && res[k].Err == nil {
			c.mu.Lock()
			c.intSizes[strings.ToLower(ps[i].tag)] = res[k].Value.ElemSize()
			c.mu.Unlock()
		}
		out[i] = c.value(items[i], ps[i], res[k].Value, res[k].Err)
	}
	return nil
}

// learnBoolArrays finds out, once per path, whether the BOOL points' arrays are BOOL arrays: Logix answers an element
// of one as a DWORD (of 32 of its bits), any other array as its own type.
func (c *conn) learnBoolArrays(ctx context.Context, ps []point, idx []int) error {
	var probe []string
	seen := map[string]bool{}
	c.mu.Lock()
	for _, i := range idx {
		p := ps[i]
		if p.wire != pb.WireType_BOOL || p.base == "" || p.bit >= 0 {
			continue
		}
		key := strings.ToLower(p.base)
		if _, known := c.boolArrays[key]; !known && !seen[key] {
			seen[key] = true
			probe = append(probe, p.base)
		}
	}
	c.mu.Unlock()
	if len(probe) == 0 {
		return nil
	}
	names := make([]string, len(probe))
	for i, b := range probe {
		names[i] = b + "[0]"
	}
	res, err := c.tags.ReadMany(ctx, names)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, r := range res {
		if i < len(probe) && r.Err == nil {
			c.boolArrays[strings.ToLower(probe[i])] = r.Value.Type == cip.TypeDWORD
		}
	}
	return nil
}

// boolArray: the point is elements of a BOOL array.
func (c *conn) boolArray(p point) bool {
	if p.wire != pb.WireType_BOOL || p.base == "" || p.bit >= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boolArrays[strings.ToLower(p.base)]
}

// readBools reads the elements of a BOOL array: the DWORDs that hold them.
func (c *conn) readBools(ctx context.Context, p point) (any, error) {
	first, last := p.index/32, (p.index+p.count-1)/32
	v, err := c.tags.Read(ctx, fmt.Sprintf("%s[%d]", p.base, first), last-first+1)
	if err != nil {
		return nil, err
	}
	vals := make([]any, p.count)
	for k := range vals {
		on, err := v.Bool(p.index%32 + k)
		if err != nil {
			return nil, problem{err}
		}
		vals[k] = on
	}
	if p.count == 1 {
		return vals[0], nil
	}
	return vals, nil
}

// result is a decoded read as the item's value; bad when it was refused or does not decode.
func (c *conn) result(it *pb.Item, v any, err error) *pb.Value {
	now := time.Now().UnixMilli()
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now)
	}
	return drv.ToValue(it.GetItemId(), v, now)
}

// value is a read as the item's wire type gives it; bad when the controller refused it or it holds another type.
func (c *conn) value(it *pb.Item, p point, v ablogix.Value, err error) *pb.Value {
	now := time.Now().UnixMilli()
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now)
	}
	if p.bit >= 0 {
		on, err := bitOfValue(v, p.bit)
		if err != nil {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now)
		}
		if p.wire == pb.WireType_BOOL {
			return drv.ToValue(it.GetItemId(), on, now)
		}
		return drv.ToValue(it.GetItemId(), map[bool]int64{true: 1}[on], now)
	}
	vals := make([]any, p.count)
	for i := range vals {
		e, err := one(v, i, p.wire)
		if err != nil {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now)
		}
		vals[i] = e
	}
	if p.count > 1 {
		return drv.ToValue(it.GetItemId(), vals, now)
	}
	return drv.ToValue(it.GetItemId(), vals[0], now)
}

// bitOfValue is bit n of an integer read.
func bitOfValue(v ablogix.Value, n int) (bool, error) {
	if v.Type == cip.TypeDWORD || v.Type == cip.TypeBOOL {
		return v.Bool(n)
	}
	if n >= 8*v.ElemSize() {
		return false, fmt.Errorf("a %s has no bit %d", v.Type, n)
	}
	if v.Type.IsSigned() {
		x, err := v.Int(0)
		return x>>n&1 == 1, err
	}
	x, err := v.Uint(0)
	return x>>n&1 == 1, err
}

// one is element i of a read, by the item's wire type.
func one(v ablogix.Value, i int, w pb.WireType) (any, error) {
	switch w {
	case pb.WireType_BOOL:
		return v.Bool(i)
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
		return v.Uint(i)
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return v.Float(i)
	case pb.WireType_STRING:
		return v.Text(i)
	}
	return v.Int(i)
}

// writeTag writes a tag point: a bit with Read-Modify-Write (the controller changes only it), a structure from JSON
// of its members, anything else as its CIP type.
func (c *conn) writeTag(ctx context.Context, it *pb.Item, p point, v any, alone bool) error {
	if p.wire == pb.WireType_BOOL && p.base != "" && p.bit < 0 {
		if err := c.learnBoolArrays(ctx, []point{p}, []int{0}); err != nil {
			return err
		}
	}
	switch {
	case p.bit >= 0:
		return c.writeBit(ctx, p.tag, p.bit, v, alone)
	case c.boolArray(p):
		if p.count > 1 {
			return refuse("the elements of a BOOL array are written one by one")
		}
		return c.writeBit(ctx, fmt.Sprintf("%s[%d]", p.base, p.index/32), p.index%32, v, alone)
	case p.wire == pb.WireType_JSON:
		return c.writeJSON(ctx, p, v)
	}
	val, err := typedAll(it.GetWireType(), v, p.count)
	if err != nil {
		return problem{err}
	}
	return c.tags.Write(ctx, p.tag, val)
}

// WriteBit writes one bit of an integer tag that a point names by its place in it.
func (c *conn) WriteBit(ctx context.Context, it *pb.Item, on bool) (*pb.WriteStatus, bool, error) {
	p, err := parse(it)
	if err != nil || p.kind != kindTag || p.bit >= 0 || p.count > 1 {
		return nil, false, nil // refused, or written, as any other point
	}
	err = c.writeBit(ctx, p.tag, int(it.GetBitIndex()), on, true)
	if cause := drv.CauseOf(err); cause != nil && cause.GetCode() == drv.CauseShared {
		return nil, false, nil // written whole, where that is allowed
	}
	st, err := statusOf(it, err)
	return st, true, err
}

// writeBit sets or clears bit n of the integer at path with Read-Modify-Write Tag, after learning its size. `alone`: by
// no other way.
func (c *conn) writeBit(ctx context.Context, path string, n int, v any, alone bool) error {
	on, err := drv.Truthy(v)
	if err != nil {
		return problem{err}
	}
	key := strings.ToLower(path)
	c.mu.Lock()
	size := c.intSizes[key]
	c.mu.Unlock()
	if size == 0 {
		cur, err := c.tags.Read(ctx, path, 1)
		if err != nil {
			return err
		}
		if size = cur.ElemSize(); cur.Type == cip.TypeBOOL || !cur.Type.IsInteger() {
			return refuse("%s is a %s, not an integer", path, cur.Type)
		}
		c.mu.Lock()
		c.intSizes[key] = size
		c.mu.Unlock()
	}
	if n >= 8*size {
		return refuse("%s has %d bits: no bit %d", path, 8*size, n)
	}
	c.mu.Lock()
	whole := c.noRMW
	c.mu.Unlock()
	if !whole {
		err := c.tags.WriteBit(ctx, fmt.Sprintf("%s.%d", path, n), size, on)
		if err == nil || !errors.Is(err, ethernetip.ErrUnsupported) {
			return err
		}
		c.mu.Lock()
		c.noRMW = true
		c.mu.Unlock()
	}
	if alone {
		return problem{drv.Shared(fmt.Sprintf("%s.%d", path, n))}
	}
	done, err := c.bits.Take(ctx)
	if err != nil {
		return err
	}
	defer done()
	// a controller without Read_Modify_Write_Tag (service not supported): the integer read, its bit changed, and
	// written back whole; a change the controller makes to its other bits in between is lost
	cur, err := c.tags.Read(ctx, path, 1)
	if err != nil {
		return err
	}
	if len(cur.Data) < size {
		return refuse("%s: %d octets read, not %d", path, len(cur.Data), size)
	}
	cur.Count, cur.Data = 1, cur.Data[:size]
	if on {
		cur.Data[n/8] |= 1 << (n % 8)
	} else {
		cur.Data[n/8] &^= 1 << (n % 8)
	}
	return c.tags.Write(ctx, path, cur)
}

// typedAll is a written value — one element, or a list of n — as the tag's CIP type carries it.
func typedAll(w pb.WireType, v any, n int) (ablogix.Value, error) {
	if n <= 1 {
		return typed(w, v)
	}
	list, ok := v.([]any)
	if !ok || len(list) != n {
		return ablogix.Value{}, fmt.Errorf("write a list of %d values", n)
	}
	out := ablogix.Value{}
	for i, x := range list {
		e, err := typed(w, x)
		if err != nil {
			return ablogix.Value{}, fmt.Errorf("element %d: %w", i, err)
		}
		if i == 0 {
			out = e
			continue
		}
		out.Count++
		out.Data = append(out.Data, e.Data...)
	}
	return out, nil
}

// typed is a written value as the tag's CIP type carries it, or why it does not fit.
func typed(w pb.WireType, v any) (ablogix.Value, error) {
	x, err := fitted(w, v)
	if err != nil {
		return ablogix.Value{}, err
	}
	t := cipType[w]
	switch x := x.(type) {
	case string:
		return ablogix.Strings(x)
	case bool:
		return ablogix.Ints(t, map[bool]int64{true: 1, false: 0}[x])
	case float64:
		return ablogix.Floats(t, x)
	case uint64:
		return ablogix.Uints(t, x)
	case int64:
		return ablogix.Ints(t, x)
	}
	return ablogix.Value{}, fmt.Errorf("cannot write a %s", strings.ToLower(w.String()))
}

// fitted is a written value as text, a bool, or a number that fits the CIP type (int64, uint64 or float64), or why
// it does not fit.
func fitted(w pb.WireType, v any) (any, error) {
	switch w {
	case pb.WireType_STRING:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%v is not text", v)
		}
		if len(s) > ablogix.StringCapacity {
			return nil, fmt.Errorf("a Logix STRING holds %d characters at most", ablogix.StringCapacity)
		}
		return s, nil
	case pb.WireType_BOOL:
		return drv.Truthy(v)
	}
	var f float64
	switch x := v.(type) {
	case int64:
		f = float64(x)
	case uint64:
		f = float64(x)
	case float64:
		f = x
	default:
		return nil, fmt.Errorf("%v is not a number", v)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%v is not a number a controller holds", v)
	}
	r, ok := ranges[w]
	if !ok {
		return nil, fmt.Errorf("cannot write a %s", strings.ToLower(w.String()))
	}
	if f < r[0] || f > r[1] {
		return nil, fmt.Errorf("%v does not fit a %s", v, strings.ToLower(typeName[w]))
	}
	switch w {
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return f, nil
	case pb.WireType_INT64:
		if i, ok := v.(int64); ok {
			return i, nil
		}
		return int64(f), nil
	case pb.WireType_UINT64:
		if u, ok := v.(uint64); ok {
			return u, nil
		}
		return uint64(f), nil
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32:
		return uint64(f), nil
	}
	return int64(f), nil
}

// ranges: the numbers each numeric wire type holds.
var ranges = map[pb.WireType][2]float64{
	pb.WireType_INT8: {math.MinInt8, math.MaxInt8}, pb.WireType_INT16: {math.MinInt16, math.MaxInt16},
	pb.WireType_INT32: {math.MinInt32, math.MaxInt32}, pb.WireType_INT64: {math.MinInt64, math.MaxInt64},
	pb.WireType_UINT8: {0, math.MaxUint8}, pb.WireType_UINT16: {0, math.MaxUint16}, pb.WireType_UINT32: {0, math.MaxUint32},
	pb.WireType_UINT64: {0, math.MaxUint64}, pb.WireType_FLOAT32: {-math.MaxFloat32, math.MaxFloat32},
	pb.WireType_FLOAT64: {-math.MaxFloat64, math.MaxFloat64},
}
