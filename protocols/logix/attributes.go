// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-ethernetip/cip"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Any CIP device's objects — a drive's parameters, an adapter's assemblies, the Identity object — are read and
// written attribute by attribute with the common services: Get_Attribute_Single and Set_Attribute_Single, and
// Get_Attributes_All and Set_Attributes_All for a whole instance (@class/instance). The data is the attribute's
// elements as the item's wire type, little-endian, as CIP carries numbers.

// request is the service that reads (or, with data, writes) the point's attribute.
func (p point) request(write bool, data []byte) cip.Request {
	if p.attribute < 0 {
		svc := cip.ServiceGetAttributesAll
		if write {
			svc = cip.ServiceSetAttributesAll
		}
		return cip.Request{Service: svc, Path: cip.ObjectPath(p.class, p.instance), Data: data}
	}
	svc := cip.ServiceGetAttributeSingle
	if write {
		svc = cip.ServiceSetAttributeSingle
	}
	return cip.Request{Service: svc, Path: cip.AttributePath(p.class, p.instance, uint16(p.attribute)), Data: data}
}

// attrData is what the device holds in the point's attribute(s).
func (c *conn) attrData(ctx context.Context, p point) ([]byte, error) {
	resp, err := c.doer.Do(ctx, p.request(false, nil))
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// readAttr reads an attribute point: a refusal (no such object or attribute) is a bad value, a failed exchange the
// connection's error.
func (c *conn) readAttr(ctx context.Context, it *pb.Item, p point) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	data, err := c.attrData(ctx, p)
	if err != nil {
		if refused(err) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
		}
		return nil, err
	}
	var v any
	switch {
	case p.bit >= 0:
		if p.bit/8 >= len(data) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
		}
		v = data[p.bit/8]>>(p.bit%8)&1 == 1
	case p.wire == pb.WireType_STRING:
		v, err = cipText(data)
	default:
		v, err = elements(p.wire, data, p.count)
	}
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	return drv.ToValue(it.GetItemId(), v, now), nil
}

// writeAttr writes an attribute point; text keeps the string form the attribute holds. A bit goes with the attribute read
// before it, which `alone` does not allow.
func (c *conn) writeAttr(ctx context.Context, p point, v any, alone bool) error {
	var data []byte
	var err error
	if p.bit >= 0 {
		if alone {
			return problem{drv.Shared(p.String())}
		}
		done, err := c.bits.Take(ctx)
		if err != nil {
			return err
		}
		defer done()
		on, err := drv.Truthy(v)
		if err != nil {
			return problem{err}
		}
		if data, err = c.attrData(ctx, p); err != nil {
			return err
		}
		if p.bit/8 >= len(data) {
			return refuse("%s holds %d octets: no bit %d", p, len(data), p.bit)
		}
		if on {
			data[p.bit/8] |= 1 << (p.bit % 8)
		} else {
			data[p.bit/8] &^= 1 << (p.bit % 8)
		}
	} else if p.wire == pb.WireType_STRING {
		s, ok := v.(string)
		if !ok {
			return refuse("%v is not text", v)
		}
		cur, err := c.attrData(ctx, p)
		if err != nil {
			return err
		}
		if data, err = cipString(cur, s); err != nil {
			return problem{err}
		}
	} else if data, err = encodeElements(p.wire, v, p.count); err != nil {
		return problem{err}
	}
	if _, err := c.doer.Do(ctx, p.request(true, data)); err != nil {
		return err
	}
	return nil
}

// String is the point's attribute as people write it (@1/1/7).
func (p point) String() string {
	if p.attribute < 0 {
		return fmt.Sprintf("@%d/%d", p.class, p.instance)
	}
	return fmt.Sprintf("@%d/%d/%d", p.class, p.instance, p.attribute)
}

// readParam reads a parameter of the EDS: its attribute, as the item's wire type — text of a parameter with named
// values is the name of the one it holds.
func (c *conn) readParam(ctx context.Context, it *pb.Item, p point) (*pb.Value, error) {
	q, ep, err := c.eds.paramPoint(p)
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()), nil
	}
	if p.wire != pb.WireType_STRING || len(ep.Enum) == 0 {
		return c.readAttr(ctx, it, q)
	}
	now := time.Now().UnixMilli()
	data, err := c.attrData(ctx, q)
	if err != nil {
		if refused(err) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
		}
		return nil, err
	}
	var n int64
	for i := len(data) - 1; i >= 0; i-- {
		n = n<<8 | int64(data[i])
	}
	for _, e := range ep.Enum {
		if e.Value == n {
			return drv.ToValue(it.GetItemId(), e.Name, now), nil
		}
	}
	return drv.ToValue(it.GetItemId(), fmt.Sprint(n), now), nil
}

// writeParam writes a parameter of the EDS, within what the EDS allows: not a read-only one, a number within its
// range, a named value by its name.
func (c *conn) writeParam(ctx context.Context, p point, v any) error {
	q, ep, err := c.eds.paramPoint(p)
	if err != nil {
		return err
	}
	if readOnly(ep) {
		return refuse("Param%d (%s) is read only", p.param, ep.Name)
	}
	if s, ok := v.(string); ok && len(ep.Enum) > 0 {
		found := false
		for _, e := range ep.Enum {
			if strings.EqualFold(e.Name, s) {
				v, found = e.Value, true
				q.wire = map[int]pb.WireType{1: pb.WireType_UINT8, 2: pb.WireType_UINT16, 4: pb.WireType_UINT32, 8: pb.WireType_UINT64}[ep.Size]
				break
			}
		}
		if !found || q.wire == pb.WireType_WIRE_UNSPECIFIED {
			return refuse("%q is not one of Param%d's values", s, p.param)
		}
	}
	lo, okLo := edsNumber(ep.Min)
	hi, okHi := edsNumber(ep.Max)
	if f, _, _, isBool, err := numeric(v); err == nil && !isBool && q.count == 1 && (lo != 0 || hi != 0) {
		// A parameter with no range states 0 to 0.
		if okLo && f < float64(lo) {
			return refuse("%v is below Param%d's least, %s", v, p.param, ep.Min)
		}
		if okHi && f > float64(hi) {
			return refuse("%v is above Param%d's most, %s", v, p.param, ep.Max)
		}
	}
	return c.writeAttr(ctx, q, v, false)
}

// numeric is a written value as a float, and whether it was a bool.
func numeric(v any) (f float64, i int64, u uint64, isBool bool, err error) {
	switch x := v.(type) {
	case int64:
		return float64(x), x, uint64(x), false, nil
	case uint64:
		return float64(x), int64(x), x, false, nil
	case float64:
		return x, int64(x), uint64(x), false, nil
	case bool:
		return 0, 0, 0, true, nil
	}
	return 0, 0, 0, false, fmt.Errorf("%v is not a number", v)
}

// The Identity object's reset types.
var resetTypes = map[string]int64{"restart": 0, "factory-defaults": 1}

// readReset is the reset point: the last reset written on this connection (0 when none), good while the device
// answers its Identity object.
func (c *conn) readReset(ctx context.Context, it *pb.Item, p point) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	if _, err := c.attrData(ctx, point{class: cip.ClassIdentity, instance: 1, attribute: 1}); err != nil {
		if refused(err) {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
		}
		return nil, err
	}
	c.mu.Lock()
	last := c.lastReset
	c.mu.Unlock()
	if p.wire == pb.WireType_STRING {
		for name, t := range resetTypes {
			if t == last {
				return drv.ToValue(it.GetItemId(), name, now), nil
			}
		}
	}
	return drv.ToValue(it.GetItemId(), last, now), nil
}

// writeReset resets the device (Identity object, service Reset): the value says which, and nothing else is taken
// for it — 0 or restart (as if its power were cycled), 1 or factory-defaults (its settings back to the factory's,
// then a restart). The device drops its connections as it restarts.
func (c *conn) writeReset(ctx context.Context, v any) error {
	t := int64(-1)
	switch x := v.(type) {
	case string:
		if n, ok := resetTypes[strings.ToLower(strings.TrimSpace(x))]; ok {
			t = n
		}
	case int64, uint64, float64:
		f, i, _, _, _ := numeric(x)
		if f == float64(i) && (i == 0 || i == 1) {
			t = i
		}
	}
	if t < 0 {
		return refuse("a reset is 0 or restart (as a power cycle), or 1 or factory-defaults (settings back to the factory's), not %v", v)
	}
	if _, err := c.doer.Do(ctx, cip.Request{Service: cip.ServiceReset, Path: cip.ObjectPath(cip.ClassIdentity, 1), Data: []byte{byte(t)}}); err != nil {
		return err
	}
	c.mu.Lock()
	c.lastReset = t
	c.mu.Unlock()
	return nil
}
