// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	canbus "github.com/otfabric/go-canbus"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/doip"
)

// listen is how long the control units on a bus have to answer who is there.
const listen = 500 * time.Millisecond

// findFor is how long the vehicles on the gateway's networks have to answer.
const findFor = 1500 * time.Millisecond

// identifiers are the data identifiers ISO 14229-1 gives a meaning.
var identifiers = []struct {
	id   uint16
	name string
}{
	{0xF190, "Vehicle identification number"}, {0xF180, "Boot software"}, {0xF181, "Application software"}, {0xF182, "Application data"},
	{0xF183, "Boot software fingerprint"}, {0xF184, "Application software fingerprint"}, {0xF185, "Application data fingerprint"}, {0xF186, "Active diagnostic session"},
	{0xF187, "Spare part number"}, {0xF188, "Software number"}, {0xF189, "Software version"}, {0xF18A, "Supplier"}, {0xF18B, "Manufacturing date"},
	{0xF18C, "Serial number"}, {0xF18D, "Supported functional units"}, {0xF18E, "Kit assembly part number"}, {0xF191, "Hardware number"},
	{0xF192, "Supplier's hardware number"}, {0xF193, "Supplier's hardware version"}, {0xF194, "Supplier's software number"}, {0xF195, "Supplier's software version"},
	{0xF196, "Type approval number"}, {0xF197, "System name or engine type"}, {0xF198, "Workshop or tester code"}, {0xF199, "Programming date"},
	{0xF19D, "Installation date"}, {0xF19E, "Diagnostic description file"},
}

// about is what the emissions diagnostics know of a vehicle (service 09).
var about = []struct {
	info byte
	name string
}{{2, "Vehicle identification number"}, {4, "Calibration numbers"}, {6, "Calibration checksums"}, {8, "How often each monitor ran, petrol"}, {0x0A, "Control unit's name"}, {0x0B, "How often each monitor ran, diesel"}}

var errFull = errors.New("the browse's limit is reached")

type browser struct {
	ctx         context.Context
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

// Browse lists the control units on the bus, and what each of them has. Each folder is asked for as it is opened.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.gone(); err != nil {
		return err
	}
	b := &browser{ctx: ctx, c: c, send: send, limit: int(req.GetLimit())}
	if err := b.children(strings.TrimSpace(req.GetFrom()), max(int(req.GetDepth()), 1)); !errors.Is(err, errFull) {
		return err
	}
	return nil
}

func (b *browser) children(parent string, depth int) error {
	if parent == "" {
		ids, err := b.c.present(b.ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			name := "Control unit " + id.String()
			if n := id.Name(); n != "" {
				name = fmt.Sprintf("%s (%s)", n, id)
			}
			if err := b.node(&pb.BrowseNode{Address: "unit@" + id.String(), Name: name, HasChildren: true}, depth); err != nil {
				return err
			}
		}
		return nil
	}
	what, at, _ := strings.Cut(parent, "@")
	id, err := ParseID(at)
	if err != nil {
		return fmt.Errorf("%q has nothing under it to browse", parent)
	}
	u, err := b.c.unitOf(&id)
	if err != nil {
		return err
	}
	at = "@" + id.String()
	if id == b.c.cfg.unit {
		at = "" // the points of the connection's own control unit need not name it
	}
	folder := func(address, name string) *pb.BrowseNode {
		return &pb.BrowseNode{Address: address + "@" + id.String(), Name: name, Parent: parent, HasChildren: true}
	}
	switch {
	case what == "unit":
		for _, n := range []*pb.BrowseNode{folder("live", "Live data"), folder("about", "About it"), folder("faults", "Faults"), folder("data", "Data identifiers")} {
			if err := b.node(n, depth); err != nil {
				return err
			}
		}
		return nil
	case what == "live":
		return b.live(u, parent, at, depth)
	case what == "about":
		return b.about(u, parent, at, depth)
	case what == "faults":
		return b.faults(u, parent, at, depth)
	case what == "data":
		// The identifiers are the maker's own, and nothing lists them: each block of 256 is asked through as it is opened.
		for high := 0; high < 0x100; high++ {
			n := folder(fmt.Sprintf("data:%02X", high), fmt.Sprintf("%02X00 to %02XFF", high, high))
			if err := b.node(drv.Described(n, drv.Say("asks the control unit for each of them")), 1); err != nil {
				return err
			}
		}
		return nil
	case strings.HasPrefix(what, "data:"):
		high, err := strconv.ParseUint(strings.TrimPrefix(what, "data:"), 16, 8)
		if err != nil {
			break
		}
		for low := range 0x100 {
			if err := b.data(u, uint16(high)<<8|uint16(low), "", parent, at, depth); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("%q has nothing under it to browse", parent)
}

// data lists one data identifier, when the control unit has it.
func (b *browser) data(u *unit, id uint16, name, parent, at string, depth int) error {
	answer, err := u.ask(b.ctx, SvcRead, byte(id>>8), byte(id))
	if is(err, CodeOutOfRange, CodeNoSuchService, CodeNoSuchSub) {
		return nil
	}
	n := &pb.BrowseNode{Address: fmt.Sprintf("did:%04X", id) + at, Name: name, Parent: parent, Readable: true, Writable: true, WireType: pb.WireType_BYTES}
	if name == "" {
		n.Name = fmt.Sprintf("%04X", id)
		for _, k := range identifiers {
			if k.id == id {
				n.Name = fmt.Sprintf("%04X %s", id, k.name)
			}
		}
	}
	var r *Refusal
	switch {
	case errors.As(err, &r):
		drv.Described(n, drv.Say("the control unit has it, and refuses it now: {why}", "why", reasons[r.Code]))
	case err != nil:
		return err
	default:
		n.WireType = guess(answer[2:])
		if looksLikeText(answer[2:]) {
			drv.Described(n, drv.Say("{bytes} bytes, now {text}", "bytes", len(answer)-2, "text", textOf(answer[2:])))
		} else {
			drv.Described(n, drv.Say("{bytes} bytes, now {text}", "bytes", len(answer)-2, "text", hexText(answer[2:])))
		}
	}
	return b.node(n, depth)
}

func hexText(b []byte) string {
	const few = 16
	if len(b) > few {
		return fmt.Sprintf("% X…", b[:few])
	}
	return fmt.Sprintf("% X", b)
}

// guess is the type a record most likely has.
func guess(b []byte) pb.WireType {
	switch {
	case looksLikeText(b):
		return pb.WireType_STRING
	case len(b) == 1:
		return pb.WireType_UINT8
	case len(b) == 2:
		return pb.WireType_UINT16
	case len(b) == 3, len(b) == 4:
		return pb.WireType_UINT32
	}
	return pb.WireType_BYTES
}

// numbers are the ones a service has, which it says itself: each answer has a bit for each of the next 32.
func (u *unit) numbers(ctx context.Context, service byte) ([]byte, error) {
	var out []byte
	for from := 0; from < 0x100; from += 0x20 {
		answer, err := u.ask(ctx, service, byte(from))
		if is(err) {
			break
		}
		if err != nil {
			return out, err
		}
		bits := answer[1:]
		if service == SvcVehicle && len(bits) == 5 {
			bits = bits[1:] // how many follow
		}
		if len(bits) < 4 {
			break
		}
		for i := range 0x20 {
			if n := from + 1 + i; bits[i/8]>>(7-i%8)&1 == 1 && n%0x20 != 0 && n < 0x100 {
				out = append(out, byte(n))
			}
		}
		if bits[3]&1 == 0 {
			break
		}
	}
	return out, nil
}

func (b *browser) live(u *unit, parent, at string, depth int) error {
	pids, err := u.numbers(b.ctx, SvcLive)
	if err != nil && !errors.Is(err, ErrSilent) {
		return err
	}
	for _, pid := range pids {
		known := livesOf(pid)
		if len(known) == 0 {
			n := &pb.BrowseNode{Address: fmt.Sprintf("pid:%02X", pid) + at, Name: fmt.Sprintf("Number %02X", pid), Parent: parent, Readable: true, WireType: pb.WireType_BYTES}
			if err := b.node(drv.Described(n, drv.Say("live data the gateway has no name for")), depth); err != nil {
				return err
			}
		}
		for _, v := range known {
			p := point{kind: kindLive, num: uint32(pid), index: v.index}
			n := &pb.BrowseNode{Address: p.String() + at, Name: v.name, Parent: parent, Readable: true, WireType: v.wire(), Unit: v.unit}
			if err := b.node(drv.Described(n, drv.Say("live data {number}", "number", fmt.Sprintf("%02X", pid))), depth); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *browser) about(u *unit, parent, at string, depth int) error {
	taken := map[string]bool{}
	for _, k := range identifiers {
		before := b.sent
		err := b.data(u, k.id, k.name, parent, at, depth)
		if errors.Is(err, ErrSilent) {
			break // it does not know the question: one that only has the emissions diagnostics
		}
		if err != nil {
			return err
		}
		taken[k.name] = b.sent > before
	}
	infos, err := u.numbers(b.ctx, SvcVehicle)
	if err != nil && !errors.Is(err, ErrSilent) {
		return err
	}
	for _, k := range about {
		if !slices.Contains(infos, k.info) {
			continue
		}
		name := k.name
		if taken[name] {
			name += " (OBD-II)" // a data identifier has it too: two points of one name cannot be told apart
		}
		n := &pb.BrowseNode{Address: fmt.Sprintf("info:%02X", k.info) + at, Name: name, Parent: parent, Readable: true, WireType: pb.WireType_STRING}
		if k.info == 6 || k.info == 8 || k.info == 0x0B {
			n.WireType = pb.WireType_BYTES
		}
		if err := b.node(drv.Described(n, drv.Say("from the emissions diagnostics")), depth); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) faults(u *unit, parent, at string, depth int) error {
	list := func(kind, words, count string) error {
		if err := b.node(&pb.BrowseNode{Address: kind + at, Name: words, Parent: parent, Readable: true, WireType: pb.WireType_STRING}, depth); err != nil {
			return err
		}
		return b.node(&pb.BrowseNode{Address: kind + ":count" + at, Name: count, Parent: parent, Readable: true, WireType: pb.WireType_UINT16}, depth)
	}
	clear := func(address, name string) error {
		return b.node(drv.Described(&pb.BrowseNode{Address: address + at, Name: name, Parent: parent, Readable: true, Writable: true, WireType: pb.WireType_BOOL},
			drv.Say("written true: the control unit is asked to clear them")), depth)
	}
	_, err := u.ask(b.ctx, SvcFaults, 2, StatusConfirmed)
	if err != nil && !is(err) && !errors.Is(err, ErrSilent) {
		return err
	}
	if err == nil {
		if err := errors.Join(list("faults:active", "Active faults", "Number of active faults"), list("faults:confirmed", "Stored faults", "Number of stored faults"),
			list("faults:pending", "Suspected faults", "Number of suspected faults"), clear("faults:clear", "Clear the faults")); err != nil {
			return err
		}
	}
	_, err = u.ask(b.ctx, SvcStored)
	if is(err) || errors.Is(err, ErrSilent) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(list("obd:stored", "Stored emissions faults", "Number of stored emissions faults"), list("obd:pending", "Suspected emissions faults", "Number of suspected emissions faults"),
		list("obd:permanent", "Permanent emissions faults", "Number of permanent emissions faults"), clear("obd:clear", "Clear the emissions faults"))
}

// present asks everybody on the bus who is there: the connection's own control unit, and those that answer the common
// request of 11-bit identifiers (7DF) or of 29-bit ones (18DB33F1).
func (c *conn) present(ctx context.Context) ([]ID, error) {
	if c.vehicle != nil {
		return c.aboard(ctx)
	}
	sub, err := c.bus.Subscribe(canbus.WithoutEcho(), canbus.WithQueueSize(1024))
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	found := map[ID]bool{c.cfg.unit: true}
	for _, ask := range [][]byte{{2, SvcTesterPresent, 0}, {2, SvcLive, 0}} {
		frame := append(slices.Clone(ask), 0xCC, 0xCC, 0xCC, 0xCC, 0xCC)
		short, _ := canbus.NewStandard(0x7DF, frame)
		long, _ := canbus.NewExtended(0x18DB33F1, frame)
		for _, f := range []canbus.Frame{short, long} {
			if err := c.bus.Send(ctx, &f); err != nil {
				if e := c.gone(); e != nil {
					return nil, e
				}
				return nil, err
			}
		}
		until, stop := context.WithTimeout(ctx, listen)
		for {
			f, err := sub.Receive(until)
			if err != nil {
				break
			}
			if id, ok := answers(&f, ask[1]); ok {
				found[id] = true
			}
		}
		stop()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]ID, 0, len(found))
	for id := range found {
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b ID) int {
		if a.Extended != b.Extended {
			if a.Extended {
				return 1
			}
			return -1
		}
		return int(a.To) - int(b.To)
	})
	return out, nil
}

// aboard asks everybody over Ethernet who is there: the connection's own control unit, the one that answers at the
// vehicle's address, and those with emissions diagnostics. The maker's others answer by their address alone.
func (c *conn) aboard(ctx context.Context) ([]ID, error) {
	found := map[uint32]bool{c.cfg.unit.To: true, uint32(c.vehicle.Entity()): true}
	all := c.vehicle.Link(doip.Everybody)
	defer all.Close()
	for _, ask := range [][]byte{{SvcTesterPresent, 0}, {SvcLive, 0}} {
		if err := all.Send(ctx, ask); errors.Is(err, doip.ErrNoUnit) || errors.Is(err, doip.ErrTimeout) {
			break // this vehicle has no address for everybody
		} else if err != nil {
			return nil, err
		}
		until, stop := context.WithTimeout(ctx, listen)
		for {
			a, err := all.Next(until)
			if err != nil {
				break
			}
			found[uint32(a.From)] = true
		}
		stop()
		if err := cmp.Or(ctx.Err(), c.gone()); err != nil {
			return nil, err
		}
	}
	out := make([]ID, 0, len(found))
	for _, to := range slices.Sorted(maps.Keys(found)) {
		out = append(out, ID{To: to, Logical: true})
	}
	return out, nil
}

// answers says whose answer to a common request a frame is: any, also a no.
func answers(f *canbus.Frame, service byte) (ID, bool) {
	b := f.Payload()
	if f.Flags&canbus.FlagError != 0 || len(b) < 3 || b[0] > 7 || b[1] != service+Answered && (b[1] != Refused || b[2] != service) {
		return ID{}, false
	}
	from := uint32(f.ID)
	switch {
	case f.Flags&canbus.FlagExtended != 0 && from>>8 == 0x18DAF1:
		return ID{To: 0x18DA00F1 | from&0xFF<<8, From: from, Extended: true}, true
	case f.Flags&canbus.FlagExtended == 0 && from >= 0x7E8 && from <= 0x7EF:
		return ID{To: from - 8, From: from}, true
	}
	return ID{}, false
}

// Discover finds the gateway's CAN interfaces, and the vehicles on its networks that answer who asks for them.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	buses := interfaces(ctx, req, send)
	vehicles, err := doip.Find(ctx, findFor)
	if err != nil {
		return cmp.Or(buses, err)
	}
	for _, v := range vehicles {
		if err := send(vehicle(v)); err != nil {
			return err
		}
	}
	if len(vehicles) > 0 {
		return nil // a gateway without CAN has found something all the same
	}
	return buses
}

func vehicle(v doip.Vehicle) *pb.DiscoveredDevice {
	cfg, _ := json.Marshal(map[string]any{"transport": "ethernet", "doipHost": v.Host})
	d := &pb.DiscoveredDevice{Name: v.VIN, ConfigJson: string(cfg)}
	if v.VIN == "" {
		d = drv.Named(d, drv.Say("Vehicle at {host}", "host", v.Host))
	}
	return drv.Found(d, drv.Say("Diagnostics over Ethernet (DoIP), control unit {unit}", "unit", fmt.Sprintf("%04X", v.Entity)), drv.Say("asking the network"))
}

func interfaces(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	return can.New().Discover(ctx, req, func(d *pb.DiscoveredDevice) error {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(d.ConfigJson), &cfg); err != nil {
			return err
		}
		if f, _ := cfg["frames"].(string); f != "fd" {
			delete(cfg, "frames")
		}
		b, _ := json.Marshal(cfg)
		d.ConfigJson = string(b)
		return send(d)
	})
}
