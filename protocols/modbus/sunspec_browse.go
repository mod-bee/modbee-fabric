// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec"
	"github.com/otfabric/go-sunspec/registry"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Browsing a SunSpec device: under "sunspec", its models in chain order; under a model, the whole model (as json),
// its points and its groups; under a repeating group, all of it (as json) and each instance; under an instance, all
// of it, its points and its groups. A point is listed with its wire type, whether it is written, its unit and, for an
// enumeration or bit field, its value texts.

// sunspecRoot is the "sunspec" node, when the connection reads SunSpec and the device has a model chain.
func (b *browser) sunspecRoot() (*pb.BrowseNode, error) {
	if !b.c.cfg.Sunspec {
		return nil, nil
	}
	d, err := b.c.sunspecDevice(b.ctx, b.c.unit)
	if errors.Is(err, errNotSunSpec) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	desc := fmt.Sprintf("%d models from register %d", len(d.Discovery.Models), d.Discovery.BaseAddress)
	if mi := d.ModelByID(1); mi != nil {
		if dm, err := d.ReadModel(b.ctx, *mi); err == nil {
			if n := commonName(dm); n != "" {
				desc = n + ": " + desc
			}
		}
	}
	return &pb.BrowseNode{Address: "sunspec", Name: "SunSpec models", HasChildren: len(d.Discovery.Models) > 0, Description: desc}, nil
}

// sunspecChildren lists what is under a SunSpec node.
func (b *browser) sunspecChildren(from string) ([]*pb.BrowseNode, error) {
	d, err := b.c.sunspecDevice(b.ctx, b.c.unit)
	if errors.Is(err, errNotSunSpec) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if from == "sunspec" {
		var nodes []*pb.BrowseNode
		seen := map[uint16]int{}
		for _, mi := range d.Discovery.Models {
			seen[mi.Header.ID]++
			a := Address{Unit: -1, Table: SunSpec, Number: int(mi.Header.ID), Instance: seen[mi.Header.ID]}
			name := fmt.Sprintf("%d %s", mi.Header.ID, mi.Name)
			if a.Instance > 1 {
				name += fmt.Sprintf(" (%d)", a.Instance)
			}
			span := []any{"from", mi.Header.StartAddress, "to", mi.Header.EndAddress}
			desc := drv.Say("registers {from} to {to}", span...)
			if mi.Schema != nil && mi.Schema.Desc != "" {
				desc = drv.Say("{model}; registers {from} to {to}", append(span, "model", mi.Schema.Desc)...)
			}
			if !mi.SchemaKnown {
				// A model the gateway has no schema of is read whole, as its registers.
				nodes = append(nodes, drv.Described(&pb.BrowseNode{Address: a.String(), Name: name, Parent: from, Readable: true,
					WireType: pb.WireType_JSON}, drv.Say("a model the gateway has no schema of, read as its registers; registers {from} to {to}", span...)))
				continue
			}
			nodes = append(nodes, drv.Described(&pb.BrowseNode{Address: a.String(), Name: name, Parent: from, HasChildren: true}, desc))
		}
		return nodes, nil
	}
	a, err := ParseAddress(from)
	if err != nil || a.Table != SunSpec {
		return nil, nil
	}
	a.Unit = -1
	t, err := resolve(a)
	if err != nil || t.model == nil || t.point != nil {
		return nil, nil
	}
	mi := modelInstance(d, a)
	if mi == nil {
		return nil, nil
	}
	dm, err := d.ReadModel(b.ctx, *mi)
	if err != nil {
		if errors.Is(err, sunspec.ErrModelChanged) {
			b.c.forget(b.c.unit)
		}
		if refused(b.c.failed(err)) || errors.Is(err, sunspec.ErrModelChanged) {
			return nil, nil
		}
		return nil, err
	}
	// The node itself, as one value: the whole model, group or instance.
	whole := t.group
	if whole == nil {
		whole = t.model.Group
	}
	self := &pb.BrowseNode{Address: from, Parent: from, Readable: true, Writable: written(whole), WireType: pb.WireType_JSON}
	if a.Name == "" {
		self.Name, self.Description = t.model.Name, "the whole model as one value (json)"
		return append([]*pb.BrowseNode{self}, b.sunspecGroup(a, "", dm.Group, t.model.Group)...), nil
	}
	steps, last := splitPath(a.Name)
	g := dm.Group
	for _, s := range steps {
		if g = instance(g, s); g == nil {
			return nil, nil
		}
	}
	if t.every {
		self.Name, self.Description = last.group, fmt.Sprintf("every %s as one value (a json list)", last.group)
		nodes := []*pb.BrowseNode{self}
		for i := range g.GroupsNamed(last.group) {
			ia := a
			ia.Name = fmt.Sprintf("%s[%d]", a.Name, i+1)
			nodes = append(nodes, &pb.BrowseNode{Address: ia.String(), Name: fmt.Sprintf("%s[%d]", last.group, i+1), Parent: from,
				HasChildren: true, Description: groupDesc(t.group)})
		}
		return nodes, nil
	}
	inst := instance(g, last)
	if inst == nil {
		return nil, nil
	}
	self.Name, self.Description = inst.Name, "the whole group as one value (json)"
	return append([]*pb.BrowseNode{self}, b.sunspecGroup(a, a.Name, inst, t.group)...), nil
}

// written: the group, or one in it, has a point a client may write.
func written(gm *registry.GroupMeta) bool {
	return slices.ContainsFunc(gm.Points, func(p registry.PointMeta) bool { return p.Access == "RW" }) || slices.ContainsFunc(gm.Groups, written)
}

// sunspecGroup lists a group instance's points and its nested groups; prefix is the instance's path ("" at the top).
func (b *browser) sunspecGroup(a Address, prefix string, g *sunspec.DecodedGroup, gm *registry.GroupMeta) []*pb.BrowseNode {
	parent := a.String()
	at := func(name string) string {
		pa := a
		pa.Name = name
		if prefix != "" {
			pa.Name = prefix + "." + name
		}
		return pa.String()
	}
	var nodes []*pb.BrowseNode
	for i := range gm.Points {
		pm := &gm.Points[i]
		if pm.Type == "pad" || (prefix == "" && (pm.Name == "ID" || pm.Name == "L")) {
			continue
		}
		n := drv.Described(&pb.BrowseNode{Address: at(pm.Name), Name: pm.Name, Parent: parent, Readable: true, Writable: pm.Access == "RW" && !b.c.cfg.ReadOnly,
			WireType: pointWire(pm), ValueTexts: valueTexts(pm), Unit: pm.Units}, pointDesc(pm, g.Point(pm.Name)))
		nodes = append(nodes, n)
	}
	for _, child := range gm.Groups {
		if child.Repeating() {
			n := len(g.GroupsNamed(child.Name))
			nodes = append(nodes, drv.Described(&pb.BrowseNode{Address: at(child.Name), Name: child.Name, Parent: parent, HasChildren: n > 0},
				drv.Say("{group}; {count} on the device", "group", groupDesc(child), "count", n)))
			continue
		}
		nodes = append(nodes, &pb.BrowseNode{Address: at(child.Name), Name: child.Name, Parent: parent, HasChildren: true, Description: groupDesc(child)})
	}
	return nodes
}

func groupDesc(gm *registry.GroupMeta) string {
	if gm.Desc != "" && gm.Desc != gm.Label {
		return strings.TrimSpace(gm.Label + ": " + gm.Desc)
	}
	return gm.Label
}

// pointDesc: a point's label and description, and what the device holds now ("not implemented" when it does not).
func pointDesc(pm *registry.PointMeta, p *sunspec.DecodedPoint) drv.Words {
	d := pm.Label
	if pm.Desc != "" && pm.Desc != pm.Label {
		d += ": " + pm.Desc
	}
	d = strings.TrimSpace(d)
	if p != nil {
		if v, ok := pointValue(p); !ok {
			return drv.Say("{point} (not implemented)", "point", d)
		} else if len(p.Symbols) > 0 {
			return drv.Say("{point} (now {value})", "point", d, "value", fmt.Sprintf("%v %s", v, strings.Join(p.Symbols, ", ")))
		} else if _, isList := v.([]any); !isList {
			return drv.Say("{point} (now {value})", "point", d, "value", strings.TrimSpace(fmt.Sprintf("%v %s", v, pm.Units)))
		}
	}
	return drv.Say("{point}", "point", d)
}

// sunspecFound: a unit a discovery found, asked for its SunSpec model chain; the settings it is reached with and how
// it is named when it has one.
func sunspecFound(ctx context.Context, cl *gomodbus.Client, u uint8, wait time.Duration) (cfg map[string]any, name string, ok bool) {
	dctx, cancel := context.WithTimeout(ctx, 4*wait)
	defer cancel()
	d, err := sunspec.Discover(dctx, cl, &sunspec.DiscoverOptions{UnitID: u})
	if err != nil {
		return nil, "", false
	}
	cfg = map[string]any{"sunspec": true, "sunspecBase": fmt.Sprint(d.Discovery.BaseAddress)}
	switch d.Discovery.BaseAddress {
	case 0, 40000, 50000:
	default:
		cfg["sunspecBase"] = "search"
	}
	if mi := d.ModelByID(1); mi != nil {
		rctx, cancel := context.WithTimeout(ctx, 4*wait)
		defer cancel()
		if dm, err := d.ReadModel(rctx, *mi); err == nil {
			name = commonName(dm)
		}
	}
	return cfg, name, true
}
