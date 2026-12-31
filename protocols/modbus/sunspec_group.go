// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/otfabric/go-sunspec"
	"github.com/otfabric/go-sunspec/registry"
)

// sunspecWrite is one point of a model or group that is written whole: its path and its value as go-sunspec takes it.
type sunspecWrite struct {
	path string
	meta *registry.PointMeta
	val  any
}

// writeSunSpecGroup writes the points a structure names, laid out as the model or group reads: a curve, or a control
// with its limits, in one write. Every value is checked before the first is sent; the points then go one after another
// in the model's own order, so a device may hold a part of them when one fails, which the refusal says. A point that is
// left out, or null, stays as it is; one the device does not let a client write is left out, or as it reads.
func (c *conn) writeSunSpecGroup(ctx context.Context, d *sunspec.Device, mi sunspec.ModelInstance, a Address, t sunspecTarget, v any) error {
	if t.model == nil || t.model.Group == nil {
		return refuse("model %d is not one of the SunSpec models the gateway knows: it is only read", a.Number)
	}
	now, err := d.ReadModel(ctx, mi)
	if err != nil {
		return c.sunspecError(d.UnitID, err)
	}
	gm := t.group
	if gm == nil {
		gm = t.model.Group
	}
	var writes []sunspecWrite
	if t.every {
		writes, err = sunspecList(now, gm, a.Name, v)
	} else {
		writes, err = sunspecGroup(now, gm, a.Name, v)
	}
	if err != nil {
		return refuse("%v", err)
	}
	if len(writes) == 0 {
		return refuse("nothing in it is written: name at least one point of %s a client may write", a)
	}
	for i, w := range writes {
		if err := c.writeSunSpecPoint(ctx, d, mi, w); err != nil {
			if i > 0 {
				return fmt.Errorf("%s, after %d of %d points were written: %w", w.path, i, len(writes), err)
			}
			return fmt.Errorf("%s: %w", w.path, err)
		}
	}
	return nil
}

// sunspecList is every instance of a repeating group, as a list in their order.
func sunspecList(now *sunspec.DecodedModel, gm *registry.GroupMeta, path string, v any) ([]sunspecWrite, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is a list, one structure for each instance", path)
	}
	var out []sunspecWrite
	for i, e := range list {
		if e == nil {
			continue
		}
		w, err := sunspecGroup(now, gm, fmt.Sprintf("%s[%d]", path, i+1), e)
		if err != nil {
			return nil, err
		}
		out = append(out, w...)
	}
	return out, nil
}

// sunspecGroup is one group instance (the model's own group at path ""), as a structure of its points and groups.
func sunspecGroup(now *sunspec.DecodedModel, gm *registry.GroupMeta, path string, v any) ([]sunspecWrite, error) {
	at := func(name string) string {
		if path == "" {
			return name
		}
		return path + "." + name
	}
	given, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s takes a structure: its points by name", at("(whole)"))
	}
	left := maps.Clone(given)
	var out []sunspecWrite
	for i := range gm.Points {
		pm := &gm.Points[i]
		x, named := left[pm.Name]
		delete(left, pm.Name)
		if !named || x == nil {
			continue
		}
		p := now.PointAt(at(pm.Name))
		if p == nil {
			return nil, fmt.Errorf("the device has no %s", at(pm.Name))
		}
		val, err := sunspecWriteValue(pm, x)
		if err != nil {
			return nil, err
		}
		if pm.Access != "RW" {
			if held, _ := pointValue(p); !sameValue(held, val) {
				return nil, fmt.Errorf("%s is read-only: leave it out", at(pm.Name))
			}
			continue
		}
		out = append(out, sunspecWrite{path: at(pm.Name), meta: pm, val: val})
	}
	for _, child := range gm.Groups {
		x, named := left[child.Name]
		delete(left, child.Name)
		if !named || x == nil {
			continue
		}
		in := sunspecGroup
		if child.Repeating() {
			in = sunspecList
		}
		w, err := in(now, child, at(child.Name), x)
		if err != nil {
			return nil, err
		}
		out = append(out, w...)
	}
	if len(left) > 0 {
		return nil, fmt.Errorf("there is no %s", at(slices.Min(slices.Collect(maps.Keys(left)))))
	}
	return out, nil
}

// sameValue: two values are the same number, or the same otherwise.
func sameValue(a, b any) bool {
	x, okX := asFloat(a)
	y, okY := asFloat(b)
	if okX && okY {
		return x == y
	}
	return reflect.DeepEqual(a, b)
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}
