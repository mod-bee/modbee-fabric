// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-canbus/candb"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

// browseListen is how long a browse hears the network first: most groups come every second or sooner.
const browseListen = 1500 * time.Millisecond

// usual are the devices that usually have an address.
var usual = map[uint8]string{0: "Engine", 1: "Second engine", 3: "Transmission", 11: "Brakes", 17: "Cruise control", 23: "Instrument cluster",
	33: "Body controller", 39: "Management computer", 49: "Cab controller", 61: "Exhaust emission controller", 249: "Diagnostic tool"}

// onRequest are the groups devices often send only when they are asked.
var onRequest = []uint32{65253, 65260, 65259, 65242, pgnDM2, 65257}

var errFull = errors.New("the browse's limit is reached")

type browser struct {
	c           *conn
	send        func(*pb.BrowseNode) error
	limit, sent int
}

func (b *browser) node(n *pb.BrowseNode, depth int) error {
	if b.limit > 0 && b.sent >= b.limit {
		return errFull
	}
	b.sent++
	if err := b.send(n); err != nil {
		return err
	}
	if n.HasChildren && depth > 1 {
		return b.children(n.Address, depth-1)
	}
	return nil
}

// Browse lists the devices on the network, the groups each has sent, and the values in them.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.gone(); err != nil {
		return err
	}
	b := &browser{c: c, send: send, limit: int(req.GetLimit())}
	parent := strings.TrimSpace(req.GetFrom())
	if err := c.hear(ctx, parent, int(req.GetDepth())); err != nil {
		return err
	}
	if err := b.children(parent, max(int(req.GetDepth()), 1)); !errors.Is(err, errFull) {
		return err
	}
	return nil
}

// hear waits for what the browse is about to list: each browse has a connection of its own, which has heard nothing yet.
// A device is asked for the groups it does not send by itself, and has the timeout for them.
func (c *conn) hear(ctx context.Context, parent string, depth int) error {
	var ks []from
	at, err := strconv.Atoi(strings.TrimPrefix(parent, "@"))
	switch {
	case parent == "bus":
		return nil
	case parent == "":
		ks = append(ks, from{j1939bus.PGNAddressClaim, anybody})
		if depth > 1 {
			for _, pgn := range onRequest {
				ks = append(ks, from{pgn, anybody})
			}
		}
	case strings.HasPrefix(parent, "@") && err == nil:
		for _, pgn := range onRequest {
			ks = append(ks, from{pgn, at})
		}
	default:
		if p, err := parse(parent); err == nil && p.kind == kindGroup {
			ks = append(ks, from{p.pgn, p.at})
		}
	}
	listen := time.NewTimer(browseListen)
	defer listen.Stop()
	asks := !c.cfg.ListenOnly && c.cfg.RequestMs > 0
	if asks {
		c.ask(ctx, ks)
	}
	if one := len(ks) == 1 && ks[0].pgn != j1939bus.PGNAddressClaim; one || len(ks) == 0 {
		return c.until(ctx, listen.C, ks, false) // one that refuses to be asked for it may still send it
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-listen.C:
	}
	if !asks || parent == "" {
		return nil
	}
	late := time.NewTimer(c.timeout)
	defer late.Stop()
	return c.until(ctx, late.C, ks, true)
}

// until waits for the groups to have come, or been refused when that is an answer, no longer than the clock.
func (c *conn) until(ctx context.Context, clock <-chan time.Time, ks []from, refusals bool) error {
	for {
		c.mu.Lock()
		arrived, open := c.arrived, false
		for _, k := range ks {
			_, came := c.last[k]
			_, no := c.refused[k]
			open = open || !came && !(refusals && no)
		}
		c.mu.Unlock()
		if !open {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-clock:
			return nil
		case <-arrived:
		}
	}
}

func (b *browser) children(parent string, depth int) error {
	switch {
	case parent == "":
		for _, d := range b.c.node.Peers() {
			name := fmt.Sprintf("Device %d", d.Address)
			if u := usual[d.Address]; u != "" {
				name = fmt.Sprintf("%s (%d)", u, d.Address)
			}
			n := &pb.BrowseNode{Address: fmt.Sprintf("@%d", d.Address), Name: name, HasChildren: true}
			if d.Claimed {
				i := d.Name.Identity()
				drv.Described(n, drv.Say("manufacturer {manufacturer}, function {function}, identity number {number}",
					"manufacturer", i.Manufacturer, "function", i.Function, "number", i.IdentityNumber))
			}
			if err := b.node(n, depth); err != nil {
				return err
			}
		}
		return b.node(drv.Described(&pb.BrowseNode{Address: "bus", Name: "Bus", HasChildren: true}, drv.Say("the bus's state, error counters and frame counters")), depth)
	case parent == "bus":
		for _, name := range busValues {
			w := pb.WireType_UINT64
			if name == "state" {
				w = pb.WireType_STRING
			}
			if err := b.node(&pb.BrowseNode{Address: "bus:" + name, Name: name, Parent: parent, Readable: true, WireType: w}, depth); err != nil {
				return err
			}
		}
		return b.node(&pb.BrowseNode{Address: "devices", Name: "devices", Parent: parent, Readable: true, WireType: pb.WireType_STRING}, depth)
	case strings.HasPrefix(parent, "@"):
		at, err := strconv.Atoi(parent[1:])
		if err != nil {
			return fmt.Errorf("%q has nothing under it to browse", parent)
		}
		return b.device(parent, at, depth)
	}
	p, err := parseFolder(parent)
	if err != nil || p.at == anybody || p.kind != kindGroup && p.kind != kindFaults {
		return fmt.Errorf("%q has nothing under it to browse", parent)
	}
	return b.group(parent, p, depth)
}

// parseFolder reads the address of what opens: a group, or a device's faults, whose address is not one of the values in it.
func parseFolder(address string) (*point, error) {
	for what, dm := range map[string]string{"faults:active@": "dm1@", "faults:previous@": "dm2@"} {
		if at, ok := strings.CutPrefix(address, what); ok {
			return parse(dm + at)
		}
	}
	return parse(address)
}

// names are the values the device has in a group now, a few of them: the groups' own names say little to who did not
// learn them.
func (b *browser) names(pgn uint32, data []byte) string {
	const few = 4
	var out []string
	for _, v := range parameters[pgn] {
		if _, err := v.take(v.wire(), data); err != nil {
			continue
		}
		if len(out) == few {
			return strings.Join(out, ", ") + "…"
		}
		out = append(out, v.name)
	}
	return strings.Join(out, ", ")
}

// device lists the groups a device has sent.
func (b *browser) device(parent string, at, depth int) error {
	c := b.c
	c.mu.Lock()
	var heard []uint32
	data := map[uint32][]byte{}
	for k, m := range c.last {
		if k.at == at && !network(k.pgn) {
			heard = append(heard, k.pgn)
			data[k.pgn] = m.data
		}
	}
	c.mu.Unlock()
	slices.Sort(heard)
	name := &pb.BrowseNode{Address: "name" + parent, Name: "Name", Parent: parent, Readable: true, WireType: pb.WireType_STRING}
	if err := b.node(drv.Described(name, drv.Say("what the device says it is")), depth); err != nil {
		return err
	}
	for _, pgn := range heard {
		n := &pb.BrowseNode{Parent: parent, Readable: true}
		switch pgn {
		case pgnDM1, pgnDM2:
			n.Address, n.Name, n.Readable, n.HasChildren = "faults:active"+parent, "Faults now", false, true
			if pgn == pgnDM2 {
				n.Address, n.Name = "faults:previous"+parent, "Faults before"
			}
		default:
			n.Address, n.Name, n.WireType = fmt.Sprintf("pgn:%d%s", pgn, parent), fmt.Sprintf("Group %d", pgn), pb.WireType_BYTES
			m := messageOf(c.db, pgn)
			if ps := parameters[pgn]; len(ps) > 0 {
				n.Name, n.HasChildren = fmt.Sprintf("%s (%s)", titles[ps[0].group], ps[0].group), true
			}
			if m != nil {
				n.Name, n.HasChildren = fmt.Sprintf("%s (%d)", m.Name, pgn), len(m.Signals) > 0
			}
			if has := b.names(pgn, data[pgn]); m == nil && has != "" {
				drv.Described(n, drv.Say("{names}; {bytes} bytes", "names", has, "bytes", len(data[pgn])))
			} else {
				drv.Described(n, drv.Say("a group of {bytes} bytes", "bytes", len(data[pgn])))
			}
			// One whose values are listed opens; its bytes as they are can still be named.
			if n.HasChildren {
				n.Readable, n.WireType = false, pb.WireType_WIRE_UNSPECIFIED
			}
			n.Writable = n.Readable && !c.cfg.ListenOnly && j1939bus.ToOne(pgn)
		}
		if err := b.node(n, depth); err != nil {
			return err
		}
	}
	return nil
}

// group lists the values in a group: those of the database, and the ones known by their number.
func (b *browser) group(parent string, p *point, depth int) error {
	c := b.c
	at := fmt.Sprintf("@%d", p.at)
	if p.kind == kindFaults {
		base := strings.TrimSuffix(p.String(), at)
		words, count, clear := "Active faults", "Number of faults", "Clear the active faults"
		if p.pgn == pgnDM2 {
			words, count, clear = "Previous faults", "Number of previous faults", "Clear the previous faults"
		}
		if err := b.node(drv.Described(&pb.BrowseNode{Address: base + at, Name: words, Parent: parent, Readable: true, WireType: pb.WireType_STRING}, drv.Say("all of them, in words")), depth); err != nil {
			return err
		}
		for _, v := range []struct {
			what, name string
			wire       pb.WireType
		}{{"count", count, pb.WireType_UINT64}, {"stop", "Stop lamp", pb.WireType_BOOL}, {"warning", "Warning lamp", pb.WireType_BOOL},
			{"malfunction", "Malfunction lamp", pb.WireType_BOOL}, {"protect", "Protect lamp", pb.WireType_BOOL}} {
			if p.pgn == pgnDM2 && v.what != "count" {
				break // the lamps are lit by the active ones
			}
			if err := b.node(&pb.BrowseNode{Address: base + ":" + v.what + at, Name: v.name, Parent: parent, Readable: true, WireType: v.wire}, depth); err != nil {
				return err
			}
		}
		what := "active"
		if p.pgn == pgnDM2 {
			what = "previous"
		}
		return b.node(drv.Described(&pb.BrowseNode{Address: "clear:" + what + at, Name: clear, Parent: parent, Readable: true, Writable: !c.cfg.ListenOnly, WireType: pb.WireType_BOOL},
			drv.Say("written true: the device is asked to clear them")), depth)
	}
	writable := !c.cfg.ListenOnly && j1939bus.ToOne(p.pgn)
	c.mu.Lock()
	last := c.last[from{p.pgn, p.at}]
	c.mu.Unlock()
	if m := messageOf(c.db, p.pgn); m != nil {
		for _, s := range m.Signals {
			n := &pb.BrowseNode{Address: m.Name + "." + s.Name + at, Name: s.Name, Parent: parent, Readable: true, Writable: writable, WireType: signalWire(s),
				Unit: s.Unit, Description: can.DescribeSignal(s)}
			if err := b.node(n, depth); err != nil {
				return err
			}
		}
	}
	for _, v := range parameters[p.pgn] {
		n := &pb.BrowseNode{Address: fmt.Sprintf("spn:%d%s", v.spn, at), Name: v.name, Parent: parent, Readable: true, Writable: writable && v.field == 0, WireType: v.wire(), Unit: v.unit}
		if texts := states[v.spn]; texts != nil {
			n.ValueTexts = &pb.ValueTexts{Mode: "value"}
			for i, t := range texts {
				if t != "" {
					n.ValueTexts.Entries = append(n.ValueTexts.Entries, &pb.ValueText{Value: strconv.Itoa(i), Text: t})
				}
			}
		}
		if _, err := v.take(n.WireType, last.data); errors.Is(err, ErrNone) {
			drv.Described(n, drv.Say("SPN {number}, the device has no value for it now", "number", v.spn))
		} else {
			drv.Described(n, drv.Say("SPN {number}", "number", v.spn))
		}
		if err := b.node(n, depth); err != nil {
			return err
		}
	}
	return nil
}

// signalWire: two bits are a switch that may also say that it has no value, unless the database gives its values names.
func signalWire(s *candb.Signal) pb.WireType {
	if s.Length == 2 && !s.Signed && s.Factor == 1 && s.Offset == 0 && len(s.Values) == 0 {
		return pb.WireType_BOOL
	}
	return can.SignalWire(s)
}

// Discover finds the gateway's CAN interfaces.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	return can.New().Discover(ctx, req, func(d *pb.DiscoveredDevice) error {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(d.ConfigJson), &cfg); err != nil {
			return err
		}
		delete(cfg, "frames")
		b, _ := json.Marshal(cfg)
		d.ConfigJson = string(b)
		return send(d)
	})
}

// titles are what the groups are about: their own abbreviations say little to who did not learn them.
var titles = map[string]string{
	"EEC1":   "Engine speed and torque",
	"EEC2":   "Accelerator and engine load",
	"EEC3":   "Engine friction and wanted speed",
	"ET1":    "Engine temperatures",
	"EFLP1":  "Oil, coolant and fuel pressures and levels",
	"EFLP2":  "Injection pressures",
	"IC1":    "Intake air and exhaust",
	"AMB":    "Surrounding air",
	"VEP1":   "Battery and alternator",
	"HOURS":  "Engine hours",
	"LFC":    "Fuel used",
	"LFE":    "Fuel rate and throttle",
	"DD":     "Fuel level and filters",
	"AT1T1":  "Exhaust fluid tank",
	"TC":     "Turbocharger",
	"ET":     "Exhaust temperatures",
	"FD":     "Fan",
	"PTO":    "Power takeoff",
	"ETC1":   "Transmission shafts and clutch",
	"ETC2":   "Gears",
	"TRF1":   "Transmission fluids",
	"EBC1":   "Brakes",
	"CCVS":   "Vehicle speed and cruise control",
	"VD":     "Distance",
	"VDHR":   "Distance, high resolution",
	"TCO1":   "Tachograph",
	"VDS":    "Direction and speed by navigation",
	"VP":     "Position",
	"TD":     "Time and date",
	"GAAC":   "Generator voltage, frequency and current",
	"GTACP":  "Generator power",
	"GTACR":  "Generator reactive power",
	"GTACE":  "Generator energy",
	"GPAAC":  "Generator phase A",
	"GPBAC":  "Generator phase B",
	"GPCAC":  "Generator phase C",
	"GPAACP": "Generator phase A power",
	"GPBACP": "Generator phase B power",
	"GPCACP": "Generator phase C power",
	"EOI":    "Engine state",
	"TSC1":   "Speed and torque asked for",
	"VI":     "Vehicle identification",
	"CI":     "Manufacturer, model and serial number",
	"SOFT":   "Software",
}
