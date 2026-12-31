// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The client roles: the PLC reads and writes other devices (an OPC UA server, a Logix PLC, PROFINET IO devices, BACnet
// controllers, CANopen nodes, S7 CPUs, Beckhoff controllers, DNP3 outstations, IEC 104 stations, IEC 61850 IEDs, KNX group addresses, SNMP
// agents and their traps) and reads the GOOSE messages and Sampled Values streams of IEC 61850 devices, through the
// gateway's drivers. One role per protocol
// node; each device under it is one connection, its points rows of the list "points": a program variable, the device's
// address in the driver's own grammar, read, write or both, and how often it is read. Values read go into the program
// before the next run of the node's task; a variable a write row names goes to the device when the program changes it
// (and again when the connection comes back; on KNX a read-and-write row's too, when its last write was not confirmed).
func init() {
	for id, typ := range map[string]string{
		"opcua-client":              "opc-ua",
		"opcua-pubsub":              "opc-ua-pubsub",
		"ethernetip-scanner":        "ethernet-ip",
		"profinet-controller":       "profinet",
		"bacnet-client":             "bacnet",
		"canopen-master":            "canopen",
		"s7-client":                 "s7",
		"ads-client":                "ads",
		"dnp3-master":               "dnp3",
		"iec104-client":             "iec-104",
		"iec61850-client":           "iec-61850",
		"iec61850-goose-subscriber": "iec-61850-goose",
		"iec61850-sv-subscriber":    "iec-61850-sv",
		"knx-client":                "knx",
		"snmp-client":               "snmp",
	} {
		plc.Register(id, func(env plc.Env) plc.Role { return newClient(env, typ) })
	}
}

// resendUnconfirmed: the drivers whose read-and-write points, when their last write was not confirmed, get the
// program's value again when the connection comes back, as write points always do. KNX: a group write lost when the
// tunnel drops is not repeated by go-knx (a toggle may not be safe to repeat), and a group address holds a state, so
// the program's present value is what the bus should have.
var resendUnconfirmed = map[string]bool{"knx": true}

const (
	defaultScanMs = 1000
	writeTimeout  = 10 * time.Second
	reopenGap     = time.Second
	goodQuality   = 192
)

// The settings of a device every client protocol has, beside its driver's own (which go to the driver as they are).
var deviceKeys = map[string]bool{"scanMs": true}

// The fields of a point row the role reads; every other field is one of the driver's point options (options_json).
var rowKeys = map[string]bool{"variable": true, "address": true, "access": true, "scanMs": true, "bit": true, "byteOrder": true,
	"wordOrder": true, "comment": true}

type point struct {
	id     uint32
	v      plc.Var
	item   *pb.Item
	access string // read, write, readwrite
	scanMs uint32
	primed bool // the program's value is known: seen once since the configuration, or the host's at it
	// cmd: how a write of the point acts on its device (driver.Commander); a command is sent only when the program
	// changes it, never its start value, never again after a reconnect. prog is the program's last value of it.
	cmd     driver.Command
	prog    any
	last    any // the device's newest good value, as put into the program (a point that reads)
	has     bool
	values  uint64
	bad     uint64
	quality uint32
	// unconfirmed: the last write of a read-and-write point was not confirmed by the device (it failed, or the link
	// ended before its answer); on a driver of resendUnconfirmed it is written again when the connection comes back.
	unconfirmed bool
}

func (p *point) reads() bool  { return p.access != "write" }
func (p *point) writes() bool { return p.access != "read" }

type device struct {
	id, name string
	node     *plc.Node // its node: its IEC object's xEnable (plc.Enabled)
	off      bool      // the program stopped it (its object's xEnable FALSE): not opened
	sig      string
	spec     *pb.ConnectionSpec
	points   []*point
	cancel   context.CancelFunc

	state       pb.LinkState
	reason      string
	upSince     time.Time
	writesOK    uint64
	writeErrors uint64
	lastError   string

	pending map[uint32]*pb.Value // writes waiting to go
	kick    chan struct{}
}

type client struct {
	env plc.Env
	typ string

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	devices map[string]*device
	byItem  map[uint32]*point
	byVar   map[int][]*point
	devOf   map[uint32]*device
	nextID  uint32
	problem []string
	// stop: the PLC program is not in RUN (Running); keep: the node's substituteOnStop is false, so the devices'
	// connections are not told (a PROFINET controller's outputs keep flowing)
	stop, keep bool

	subMu sync.Mutex
	sub   *stream[pb.SubscriptionCtl, pb.ValueBatch]
}

func newClient(env plc.Env, typ string) *client {
	setDir(env.Home())
	ctx, cancel := context.WithCancel(context.Background())
	return &client{env: env, typ: typ, ctx: ctx, cancel: cancel, devices: map[string]*device{}, byItem: map[uint32]*point{},
		byVar: map[int][]*point{}, devOf: map[uint32]*device{}}
}

// wireOf is the driver's wire type for a program variable's type.
func wireOf(t plc.Type) pb.WireType {
	switch t {
	case plc.BOOL:
		return pb.WireType_BOOL
	case plc.SINT:
		return pb.WireType_INT8
	case plc.USINT, plc.BYTE:
		return pb.WireType_UINT8
	case plc.INT:
		return pb.WireType_INT16
	case plc.UINT, plc.WORD:
		return pb.WireType_UINT16
	case plc.DINT:
		return pb.WireType_INT32
	case plc.UDINT, plc.DWORD:
		return pb.WireType_UINT32
	case plc.LINT:
		return pb.WireType_INT64
	case plc.ULINT, plc.LWORD:
		return pb.WireType_UINT64
	case plc.REAL:
		return pb.WireType_FLOAT32
	case plc.LREAL:
		return pb.WireType_FLOAT64
	case plc.TIME:
		return pb.WireType_INT32 // a duration in milliseconds, as devices keep one (an S7 TIME)
	case plc.STR:
		return pb.WireType_STRING
	}
	return pb.WireType_WIRE_UNSPECIFIED
}

func orderOf(s string) pb.ByteOrder {
	switch strings.ToLower(s) {
	case "big":
		return pb.ByteOrder_BIG
	case "little":
		return pb.ByteOrder_LITTLE
	}
	return pb.ByteOrder_ORDER_DEFAULT
}

// build reads a device node: its connection and its points (their variables' numbers left out of its signature, so
// that a download that only moved variables keeps the connection).
func (c *client) build(ctx context.Context, host *localHost, d *plc.Node, problems *[]string) (*device, error) {
	var set map[string]json.RawMessage
	if len(d.Settings) > 0 && string(d.Settings) != "null" {
		if err := json.Unmarshal(d.Settings, &set); err != nil {
			return nil, fmt.Errorf("%s: its settings: %w", d.Name, err)
		}
	}
	cfg := map[string]json.RawMessage{}
	dev := &device{id: d.ID, name: d.Name, node: d, kick: make(chan struct{}, 1), pending: map[uint32]*pb.Value{}}
	scan := uint32(defaultScanMs)
	for k, v := range set {
		switch k {
		case "scanMs":
			var n uint32
			if json.Unmarshal(v, &n) == nil && n > 0 {
				scan = n
			}
		default:
			if !deviceKeys[k] {
				cfg[k] = v
			}
		}
	}
	if shape := shapes[c.typ]; shape != nil {
		if err := shape(cfg, d); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	cj, _ := json.Marshal(cfg)
	dev.spec = &pb.ConnectionSpec{ConnectionId: d.ID, Type: c.typ, ConfigJson: string(cj)}
	var rows []map[string]json.RawMessage
	if err := d.Rows("points", &rows); err != nil {
		return nil, err
	}
	sig := []any{c.typ, string(cj)}
	for i, r := range rows {
		var v plc.Var
		if raw, ok := r["variable"]; !ok || string(raw) == "null" || json.Unmarshal(raw, &v) != nil || v.Name == "" {
			continue // a row without a variable the build knows: the IDE says so
		}
		var addr, access, bo, wo string
		_ = json.Unmarshal(r["address"], &addr)
		_ = json.Unmarshal(r["access"], &access)
		_ = json.Unmarshal(r["byteOrder"], &bo)
		_ = json.Unmarshal(r["wordOrder"], &wo)
		if access == "" {
			access = "read"
		}
		p := &point{v: v, access: access, scanMs: scan}
		var ms uint32
		if json.Unmarshal(r["scanMs"], &ms) == nil && ms > 0 {
			p.scanMs = ms
		}
		bit := int32(-1)
		var b int32
		if raw, ok := r["bit"]; ok && json.Unmarshal(raw, &b) == nil && b >= 0 {
			bit = b
		}
		opts := map[string]json.RawMessage{}
		for k, x := range r {
			if !rowKeys[k] {
				opts[k] = x
			}
		}
		oj := ""
		if len(opts) > 0 {
			b, _ := json.Marshal(opts)
			oj = string(b)
		}
		wt := wireOf(v.Type)
		if wt == pb.WireType_WIRE_UNSPECIFIED {
			*problems = append(*problems, fmt.Sprintf("%s row %d: %s is a %s, which no device point is", d.Name, i+1, v.Name, v.Type))
			continue
		}
		p.item = &pb.Item{Address: strings.TrimSpace(addr), WireType: wt, ByteOrder: orderOf(bo), WordOrder: orderOf(wo), BitIndex: bit,
			StringLength: uint32(v.Length), Count: 1, OptionsJson: oj}
		// the driver's own check of the address, as the gateway makes it before a tag is saved
		vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := host.ValidateAddress(vctx, &pb.AddressCheck{Type: c.typ, Address: p.item.Address, WireType: wt, Count: 1, BitIndex: bit,
			StringLength: p.item.StringLength, OptionsJson: oj})
		cancel()
		if err != nil {
			return nil, err
		}
		if !res.GetOk() {
			*problems = append(*problems, fmt.Sprintf("%s row %d (%s): address %q: %s", d.Name, i+1, v.Name, addr, own(res.GetError())))
			continue
		}
		if n := res.GetNormalized(); n != "" {
			p.item.Address = n
		}
		p.cmd = host.h.CommandOf(c.typ, p.item)
		// a variable the program already has (a configuration that keeps it): its value now is its start value, so
		// the program's next change of it is a change (the runtime's copy of an unchanged variable is not passed on)
		if x, ok := c.env.Value(p.v.V); ok {
			p.primed, p.prog = true, x
		}
		dev.points = append(dev.points, p)
		sig = append(sig, p.item.Address, p.item.WireType, p.item.ByteOrder, p.item.WordOrder, p.item.BitIndex, p.item.StringLength,
			p.item.OptionsJson, p.access, p.scanMs)
	}
	b, _ := json.Marshal(sig)
	dev.sig = string(b)
	return dev, nil
}

func (c *client) Apply(ctx context.Context, n *plc.Node) error {
	host := drivers()
	var problems []string
	var set struct {
		SubstituteOnStop *bool `json:"substituteOnStop"`
	}
	if err := n.SettingsInto(&set); err != nil {
		problems = append(problems, err.Error())
	}
	next := map[string]*device{}
	var order []string
	for _, d := range n.Children {
		if d.Kind != "device" {
			continue
		}
		dev, err := c.build(ctx, host, d, &problems)
		if err != nil {
			problems = append(problems, own(err.Error()))
			continue
		}
		next[d.ID] = dev
		order = append(order, d.ID)
	}
	if err := c.stream(host); err != nil {
		return err
	}

	c.mu.Lock()
	var gone []*device
	for id, old := range c.devices {
		if nd := next[id]; nd == nil || nd.sig != old.sig {
			gone = append(gone, old)
			delete(c.devices, id)
		}
	}
	for _, old := range gone {
		c.forget(old)
	}
	var fresh, kept []*device
	for _, id := range order {
		nd := next[id]
		if old := c.devices[id]; old != nil {
			// the same connection and points: the variables they name may have new numbers
			for i, p := range old.points {
				p.v = nd.points[i].v
				p.primed, p.prog = nd.points[i].primed, nd.points[i].prog
			}
			old.name, old.node = nd.name, nd.node
			kept = append(kept, old)
			continue
		}
		for _, p := range nd.points {
			c.nextID++
			p.id = c.nextID
			p.item.ItemId = p.id
			c.byItem[p.id] = p
			c.devOf[p.id] = nd
		}
		c.devices[id] = nd
		fresh = append(fresh, nd)
	}
	c.byVar = map[int][]*point{}
	for _, d := range c.devices {
		for _, p := range d.points {
			c.byVar[p.v.V] = append(c.byVar[p.v.V], p)
		}
	}
	c.problem = problems
	c.keep = set.SubstituteOnStop != nil && !*set.SubstituteOnStop
	run := !c.stop || c.keep
	ids := make([]string, 0, len(c.devices))
	for id := range c.devices {
		ids = append(ids, id)
	}
	c.mu.Unlock()

	for _, old := range gone {
		c.closeDevice(host, old)
		host.h.SetRun(old.id, true) // forgotten (a device of the same id is told again below)
	}
	// before a new device is opened: dialled while the program stops, it starts so
	for _, id := range ids {
		host.h.SetRun(id, run)
	}
	for _, d := range fresh {
		if !plc.Enabled(c.env, d.node) {
			c.mu.Lock()
			d.off = true
			c.mu.Unlock()
			c.env.Logf("%s: stopped by the program (xEnable FALSE)", d.name)
			plc.ReportState(c.env, d.id, plc.NodeState{State: plc.StateDisabled, Connected: plc.Bool(false)})
			continue
		}
		c.openDevice(host, d)
	}
	for _, d := range kept {
		c.Switch(d.id, plc.Enabled(c.env, d.node))
	}
	// a kept device's inputs go to their variables again: the numbers may be new, a cold start set them to their start
	// values, and the driver sends only what changes
	for _, d := range kept {
		c.restore(d, false)
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// forget takes a device's points out of the maps (c.mu held).
func (c *client) forget(d *device) {
	for _, p := range d.points {
		delete(c.byItem, p.id)
		delete(c.devOf, p.id)
	}
}

// stream is the role's one Subscribe stream to the driver host: every device's scan classes and points go on it, the
// values that changed come back on it.
func (c *client) stream(host *localHost) error {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	if c.sub != nil {
		return nil
	}
	s, err := host.Subscribe(c.ctx)
	if err != nil {
		return fmt.Errorf("the drivers' subscriptions: %w", err)
	}
	c.sub = s
	go c.receive(host, s)
	return nil
}

func (c *client) receive(host *localHost, s *stream[pb.SubscriptionCtl, pb.ValueBatch]) {
	for {
		b, err := s.Recv()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			c.env.Logf("the drivers' subscriptions ended (%v): set up again", err)
			c.subMu.Lock()
			c.sub = nil
			c.subMu.Unlock()
			time.Sleep(reopenGap)
			if c.stream(host) == nil {
				c.mu.Lock()
				devs := make([]*device, 0, len(c.devices))
				for _, d := range c.devices {
					devs = append(devs, d)
				}
				c.mu.Unlock()
				for _, d := range devs {
					c.subscribe(d, nil)
				}
			}
			return
		}
		c.values(b.GetValues())
	}
}

// values puts what the driver read into the program, a report's values together (plc.WriteAll: a trap's count and its
// variable bindings, a frame's inputs, before the same run of their task).
func (c *client) values(vals []*pb.Value) {
	var out []plc.Value
	var notes []string
	c.mu.Lock()
	for _, v := range vals {
		p := c.byItem[v.GetItemId()]
		if p == nil {
			continue
		}
		was := p.quality
		p.quality = v.GetQuality()
		if v.GetQuality() != goodQuality || v.GetV() == nil {
			p.bad++
			if was != v.GetQuality() {
				notes = append(notes, fmt.Sprintf("%s: %s (%s): %s", c.devOf[p.id].name, p.v.Name, p.item.GetAddress(), qualityText(v.GetQuality())))
			}
			continue
		}
		if was != goodQuality && was != 0 {
			notes = append(notes, fmt.Sprintf("%s: %s (%s): good again", c.devOf[p.id].name, p.v.Name, p.item.GetAddress()))
		}
		p.values++
		p.last, p.has = fromPB(v), true
		out = append(out, plc.Value{Var: p.v.V, Value: p.last})
	}
	c.mu.Unlock()
	for _, n := range notes {
		c.env.Logf("%s", n)
	}
	if err := plc.WriteAll(c.env, out); err != nil {
		c.env.Logf("%v", err)
	}
}

// subscribe tells the driver host a device's scan classes and points to read (and which of its old points to drop).
func (c *client) subscribe(d *device, remove []uint32) {
	ctl := &pb.SubscriptionCtl{ConnectionId: d.id, Remove: remove}
	classes := map[uint32]bool{}
	for _, p := range d.points {
		if !p.reads() {
			continue
		}
		name := fmt.Sprintf("%dms", p.scanMs)
		if !classes[p.scanMs] {
			classes[p.scanMs] = true
			ctl.ScanClasses = append(ctl.ScanClasses, &pb.ScanClass{Name: name, PeriodMs: p.scanMs})
		}
		ctl.Add = append(ctl.Add, &pb.SubscriptionCtl_Assign{Item: p.item, ScanClass: name})
	}
	if len(ctl.ScanClasses) == 0 && len(remove) == 0 {
		return
	}
	c.subMu.Lock()
	defer c.subMu.Unlock()
	if c.sub != nil {
		if err := c.sub.Send(ctl); err != nil {
			c.env.Logf("%s: %v", d.name, err)
		}
	}
}

func (c *client) openDevice(host *localHost, d *device) {
	ctx, cancel := context.WithCancel(c.ctx)
	d.cancel = cancel
	c.subscribe(d, nil)
	go c.hold(ctx, host, d)
	go c.writer(ctx, host, d)
}

func (c *client) closeDevice(host *localHost, d *device) {
	var ids []uint32
	for _, p := range d.points {
		ids = append(ids, p.id)
	}
	c.subMu.Lock()
	if c.sub != nil && len(ids) > 0 {
		_ = c.sub.Send(&pb.SubscriptionCtl{ConnectionId: d.id, ScanClasses: []*pb.ScanClass{{Name: "off", PeriodMs: 0}}, Remove: ids})
	}
	c.subMu.Unlock()
	if d.cancel != nil {
		d.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = host.Close(ctx, &pb.ConnectionRef{ConnectionId: d.id})
	c.reportDevice(d, pb.LinkState_OFF, "")
}

// Switch stops a device (its connection closed, its object DISABLED) or starts it again: the program set its object's
// xEnable, or confirmed its error (plc.Switcher).
func (c *client) Switch(id string, on bool) {
	c.mu.Lock()
	d := c.devices[id]
	if d == nil || d.off == !on {
		c.mu.Unlock()
		return
	}
	d.off = !on
	c.mu.Unlock()
	host := drivers()
	if on {
		c.env.Logf("%s: started again by the program", d.name)
		c.openDevice(host, d)
		return
	}
	c.env.Logf("%s: stopped by the program (xEnable FALSE)", d.name)
	c.closeDevice(host, d)
	plc.ReportState(c.env, d.id, plc.NodeState{State: plc.StateDisabled, Connected: plc.Bool(false)})
}

// reportDevice gives the device's IEC object (MB_DEVICE: eState, xRunning, xError, sLastError, xConnected) its
// connection's state: running while it is up, an error (its reason) while the driver host dials it again or it is
// down, stopped when it is closed.
func (c *client) reportDevice(d *device, st pb.LinkState, reason string) {
	c.mu.Lock()
	off := d.off
	c.mu.Unlock()
	if off {
		return // the program stopped it: its object says DISABLED (Switch), whatever its connection did last
	}
	s := plc.NodeState{Connected: plc.Bool(st == pb.LinkState_UP)}
	switch st {
	case pb.LinkState_UP:
		s.State = plc.StateRunning
	case pb.LinkState_OFF:
		s.State = plc.StateStopped
	default:
		s.State, s.Error = plc.StateError, reason
		if s.Error == "" {
			s.Error = "not connected"
		}
	}
	plc.ReportState(c.env, d.id, s)
}

// hold keeps a device's connection open (the driver host dials and redials it) and follows its state.
func (c *client) hold(ctx context.Context, host *localHost, d *device) {
	for ctx.Err() == nil {
		s, err := host.Open(ctx, d.spec)
		if err == nil {
			for {
				ev, err := s.Recv()
				if err != nil {
					break
				}
				c.mu.Lock()
				was := d.state
				d.state, d.reason = ev.GetState(), own(ev.GetReason())
				if d.state == pb.LinkState_UP && was != pb.LinkState_UP {
					d.upSince = time.Now()
				}
				c.mu.Unlock()
				up := ev.GetState() == pb.LinkState_UP
				c.reportDevice(d, ev.GetState(), own(ev.GetReason()))
				if up && was != pb.LinkState_UP {
					c.env.Logf("%s: connected", d.name)
					c.resend(d)
				} else if !up && was == pb.LinkState_UP {
					c.env.Logf("%s: %s (%s)", d.name, strings.ToLower(ev.GetState().String()), own(ev.GetReason()))
				}
			}
		} else {
			c.mu.Lock()
			d.state, d.reason = pb.LinkState_DOWN, own(err.Error())
			c.mu.Unlock()
			c.reportDevice(d, pb.LinkState_DOWN, own(err.Error()))
		}
		select {
		case <-ctx.Done():
		case <-time.After(reopenGap):
		}
	}
}

// Reset: the program's cold start. Each point's next value from the program is its start value, a read-and-write
// point's not to be written; the devices' values go into the program again (the driver sends only what changes).
func (c *client) Reset() {
	c.mu.Lock()
	var ds []*device
	for _, d := range c.devices {
		for _, p := range d.points {
			p.primed = false
		}
		ds = append(ds, d)
	}
	c.mu.Unlock()
	for _, d := range ds {
		c.restore(d, true)
	}
}

// restore puts a device's inputs into the program again: the newest value of each point
// that only reads (both: and of each that reads and writes).
func (c *client) restore(d *device, both bool) {
	var out []plc.Value
	c.mu.Lock()
	for _, p := range d.points {
		if (p.access == "read" || both && p.access == "readwrite") && p.has {
			out = append(out, plc.Value{Var: p.v.V, Value: p.last})
		}
	}
	c.mu.Unlock()
	_ = plc.WriteAll(c.env, out)
}

// resend queues the program's values of a device's write points again (the connection came back), and of its
// read-and-write points whose last write was not confirmed (resendUnconfirmed).
func (c *client) resend(d *device) {
	c.mu.Lock()
	var ps []*point
	for _, p := range d.points {
		if p.cmd == driver.NotCommand && (p.access == "write" || p.unconfirmed) {
			p.unconfirmed = false
			ps = append(ps, p)
		}
	}
	c.mu.Unlock()
	for _, p := range ps {
		if v, ok := c.env.Value(p.v.V); ok {
			c.queue(d, p, v)
		}
	}
}

func (c *client) queue(d *device, p *point, v any) {
	pv := toPB(v)
	if pv == nil {
		return
	}
	pv.ItemId = p.id
	c.mu.Lock()
	if p.cmd != driver.NotCommand && d.state != pb.LinkState_UP {
		// not kept to act later, when the device is back
		d.writeErrors++
		d.lastError = "not sent: the device is not connected"
		c.mu.Unlock()
		return
	}
	d.pending[p.id] = pv
	c.mu.Unlock()
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// writer sends a device's queued writes, the newest value of each point, while it is connected.
func (c *client) writer(ctx context.Context, host *localHost, d *device) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
		}
		c.mu.Lock()
		if d.state != pb.LinkState_UP {
			for id := range d.pending {
				if p := c.byItem[id]; p != nil && p.cmd != driver.NotCommand {
					delete(d.pending, id) // a command is not kept to act later, when the device is back
					d.writeErrors++
					d.lastError = "not sent: the device is not connected"
				}
			}
		}
		if d.state != pb.LinkState_UP || len(d.pending) == 0 {
			c.mu.Unlock()
			continue // kept until it is (resend kicks again)
		}
		batch := &pb.WriteBatch{ConnectionId: d.id, TimeoutMs: uint32(writeTimeout / time.Millisecond)}
		for id, v := range d.pending {
			if p := c.byItem[id]; p != nil {
				batch.Items = append(batch.Items, &pb.WriteItem{Item: p.item, Value: v})
			}
		}
		d.pending = map[uint32]*pb.Value{}
		c.mu.Unlock()
		sort.Slice(batch.Items, func(i, j int) bool { return batch.Items[i].Item.ItemId < batch.Items[j].Item.ItemId })
		began := time.Now()
		wctx, cancel := context.WithTimeout(ctx, writeTimeout+2*time.Second)
		res, err := host.Write(wctx, batch)
		cancel()
		var again []*point
		c.mu.Lock()
		if err != nil {
			d.writeErrors += uint64(len(batch.Items))
			d.lastError = own(err.Error())
			for _, it := range batch.Items {
				if p := c.unconfirmedLocked(d, it.Item.GetItemId(), began); p != nil {
					again = append(again, p)
				}
			}
		} else {
			for _, st := range res.GetItems() {
				if st.GetOk() {
					d.writesOK++
					if p := c.byItem[st.GetItemId()]; p != nil {
						p.unconfirmed = false
					}
				} else {
					d.writeErrors++
					d.lastError = own(st.GetError())
					if p := c.unconfirmedLocked(d, st.GetItemId(), began); p != nil {
						again = append(again, p)
					}
				}
			}
		}
		c.mu.Unlock()
		if err != nil {
			c.env.Logf("%s: write: %v", d.name, err)
		}
		for _, p := range again {
			if v, ok := c.env.Value(p.v.V); ok {
				c.queue(d, p, v)
			}
		}
	}
}

// unconfirmedLocked marks a read-and-write point whose write was not confirmed, on a driver of resendUnconfirmed, to be
// written again when the connection comes back; it is the point when the connection already came back while the write
// was out (its resend has run): write it again now. c.mu held.
func (c *client) unconfirmedLocked(d *device, id uint32, began time.Time) *point {
	p := c.byItem[id]
	if p == nil || p.access != "readwrite" || p.cmd != driver.NotCommand || !resendUnconfirmed[c.typ] {
		return nil // a command is not sent again: it acted, or it is not to act later
	}
	if d.state == pb.LinkState_UP && d.upSince.After(began) {
		return p
	}
	p.unconfirmed = true
	return nil
}

func (c *client) Changed(vals []plc.Value) {
	type job struct {
		d *device
		p *point
		v any
	}
	var jobs []job
	type in struct {
		v   int
		val any
	}
	var inputs []in
	c.mu.Lock()
	for _, v := range vals {
		// an input the program's copy of which changed (a cold start, the program writing it): the device's value
		// again, as an input image is refreshed. Not a variable a point writes: there it is the program's to set.
		if !v.Echo {
			if x, ok := c.input(v.Var); ok {
				inputs = append(inputs, in{v.Var, x})
			}
		}
		for _, p := range c.byVar[v.Var] {
			if !p.writes() {
				continue
			}
			first := !p.primed
			p.primed = true
			prev := p.prog
			p.prog = v.Value
			// a read-and-write point's first value is the program's start value, not a change: the device keeps its
			// own; a command's start value is not one either
			if v.Echo || (first && (p.access == "readwrite" || p.cmd != driver.NotCommand)) {
				continue
			}
			if p.cmd != driver.NotCommand && !acts(p.cmd, prev, v.Value) {
				continue
			}
			jobs = append(jobs, job{c.devOf[p.id], p, v.Value})
		}
	}
	c.mu.Unlock()
	for _, x := range inputs {
		_ = c.env.Write(x.v, x.val)
	}
	for _, j := range jobs {
		if j.d != nil {
			c.queue(j.d, j.p, j.v)
		}
	}
}

// acts: whether the program's change of a command point from prev to v is sent. Empty text is not a command; a
// Trigger's BOOL runs its function when it turns TRUE (as a function block's Execute), not when it turns FALSE.
func acts(cmd driver.Command, prev, v any) bool {
	switch x := v.(type) {
	case string:
		return x != ""
	case bool:
		was, _ := prev.(bool)
		return cmd != driver.Trigger || (x && !was)
	}
	return true
}

// input is the device's value of a variable that is only an input (a point that reads), if it has one (c.mu held).
func (c *client) input(v int) (any, bool) {
	var val any
	has := false
	for _, p := range c.byVar[v] {
		if p.writes() {
			return nil, false
		}
		if p.has {
			val, has = p.last, true
		}
	}
	return val, has
}

// Running: the PLC program went to RUN or out of it. The devices' connections follow it (plc.Runner, driver.Runner: a
// PROFINET device applies its substitute values while the program stops) unless the node's substituteOnStop is false.
func (c *client) Running(run bool) {
	c.mu.Lock()
	c.stop = !run
	run = run || c.keep
	ids := make([]string, 0, len(c.devices))
	for id := range c.devices {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	host := drivers()
	for _, id := range ids {
		host.h.SetRun(id, run)
	}
}

func (c *client) Status() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	type dev struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		State       string `json:"state"`
		Reason      string `json:"reason,omitempty"`
		Points      int    `json:"points"`
		Values      uint64 `json:"values"`
		Bad         uint64 `json:"bad"`
		Writes      uint64 `json:"writes"`
		WriteErrors uint64 `json:"writeErrors"`
		LastError   string `json:"lastError,omitempty"`
	}
	out := struct {
		Driver   string   `json:"driver"`
		Devices  []dev    `json:"devices"`
		Problems []string `json:"problems,omitempty"`
	}{Driver: c.typ, Devices: []dev{}, Problems: c.problem}
	for _, d := range c.devices {
		x := dev{ID: d.id, Name: d.name, State: strings.ToLower(d.state.String()), Reason: d.reason, Points: len(d.points),
			Writes: d.writesOK, WriteErrors: d.writeErrors, LastError: d.lastError}
		for _, p := range d.points {
			x.Values += p.values
			x.Bad += p.bad
		}
		out.Devices = append(out.Devices, x)
	}
	sort.Slice(out.Devices, func(i, j int) bool { return out.Devices[i].Name < out.Devices[j].Name })
	return out
}

func (c *client) Close() {
	host := drivers()
	c.mu.Lock()
	devs := make([]*device, 0, len(c.devices))
	for _, d := range c.devices {
		devs = append(devs, d)
	}
	c.devices = map[string]*device{}
	c.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range devs {
		wg.Add(1)
		go func(d *device) { defer wg.Done(); c.closeDevice(host, d) }(d)
	}
	wg.Wait()
	c.cancel()
}

// fromPB is a driver's value as a Go value plc.Encode takes.
func fromPB(v *pb.Value) any {
	switch x := v.GetV().(type) {
	case *pb.Value_B:
		return x.B
	case *pb.Value_I:
		return x.I
	case *pb.Value_U:
		return x.U
	case *pb.Value_D:
		return x.D
	case *pb.Value_S:
		return x.S
	case *pb.Value_Raw:
		return string(x.Raw)
	case *pb.Value_Json:
		return x.Json
	}
	return nil
}

// toPB is a program's value (plc.Decode's types) as a driver's value.
func toPB(v any) *pb.Value {
	switch x := v.(type) {
	case bool:
		return &pb.Value{V: &pb.Value_B{B: x}}
	case int64:
		return &pb.Value{V: &pb.Value_I{I: x}}
	case uint64:
		return &pb.Value{V: &pb.Value_U{U: x}}
	case float64:
		return &pb.Value{V: &pb.Value_D{D: x}}
	case time.Duration:
		return &pb.Value{V: &pb.Value_I{I: x.Milliseconds()}}
	case string:
		return &pb.Value{V: &pb.Value_S{S: x}}
	}
	return nil
}

// qualityText is the platform's OPC quality (driver.proto's Value.quality) in words.
func qualityText(q uint32) string {
	switch q {
	case 257:
		return "last known value"
	case 512:
		return "bad"
	case 516:
		return "stale"
	case 522:
		return "not connected"
	}
	return fmt.Sprintf("quality %d", q)
}

// own words a driver's text for the controller: the drivers are the ModBee gateway's too, and name it ("this gateway
// has no CAN interface vcan0").
var ownWords = strings.NewReplacer(
	// raw Ethernet (GOOSE): on the controller the runtime holds CAP_NET_RAW and its fabric program inherits it
	"raw Ethernet needs CAP_NET_RAW, which the gateway gives its IEC 61850 driver: on Linux its service holds it, in Docker add cap_add NET_RAW",
	rawEthernet,
	"this gateway", "this controller", "This gateway", "This controller",
	"the gateway's", "the controller's", "The gateway's", "The controller's", "the gateway", "the controller",
	"The gateway", "The controller", "a Linux gateway", "a Linux controller", "a gateway", "a controller")

func own(s string) string { return ownWords.Replace(s) }

// rawEthernet: where the controller's permission for raw Ethernet comes from (runtime/linux/README.md of modbee-plc).
const rawEthernet = "raw Ethernet needs CAP_NET_RAW: the modbee-plc service gives it to the runtime, whose fabric program inherits it; " +
	"in Docker run the controller with --user 0 --cap-add NET_RAW"

// shapes turn what the IDE has as settings and lists into a driver's own config where they differ: a structure the
// gateway's forms edit with a widget of their own is tables in the IDE.
var shapes = map[string]func(cfg map[string]json.RawMessage, d *plc.Node) error{
	"profinet": profinetLayout,
}

// profinetLayout: the device access point (setting dap) and the lists modules and parameters, as the PROFINET
// driver's layout. None of them: the GSDML file's defaults.
func profinetLayout(cfg map[string]json.RawMessage, d *plc.Node) error {
	type sub struct {
		Subslot   uint16 `json:"subslot"`
		Submodule string `json:"submodule"`
	}
	type mod struct {
		Slot       uint16 `json:"slot"`
		Module     string `json:"module"`
		Submodules []sub  `json:"submodules,omitempty"`
	}
	type param struct {
		Slot    uint16            `json:"slot"`
		Subslot uint16            `json:"subslot"`
		Index   uint16            `json:"index"`
		Values  map[string]string `json:"values"`
	}
	var layout struct {
		DAP        string  `json:"dap,omitempty"`
		Modules    []mod   `json:"modules,omitempty"`
		Parameters []param `json:"parameters,omitempty"`
	}
	if raw, ok := cfg["dap"]; ok {
		_ = json.Unmarshal(raw, &layout.DAP)
		layout.DAP = strings.TrimSpace(layout.DAP)
		delete(cfg, "dap")
	}
	var mods []struct {
		Slot       *uint16 `json:"slot"`
		Module     string  `json:"module"`
		Submodules string  `json:"submodules"`
	}
	if err := d.Rows("modules", &mods); err != nil {
		return err
	}
	for i, m := range mods {
		if m.Slot == nil || strings.TrimSpace(m.Module) == "" {
			return fmt.Errorf("modules row %d: a slot and a module", i+1)
		}
		x := mod{Slot: *m.Slot, Module: strings.TrimSpace(m.Module)}
		for _, part := range strings.Split(m.Submodules, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			at, id, ok := strings.Cut(part, "=")
			n, err := strconv.ParseUint(strings.TrimSpace(at), 10, 16)
			if !ok || err != nil {
				return fmt.Errorf("modules row %d: submodules %q: subslot=ID, separated by commas", i+1, part)
			}
			x.Submodules = append(x.Submodules, sub{Subslot: uint16(n), Submodule: strings.TrimSpace(id)})
		}
		layout.Modules = append(layout.Modules, x)
	}
	var params []struct {
		Slot    *uint16 `json:"slot"`
		Subslot *uint16 `json:"subslot"`
		Index   *uint16 `json:"index"`
		Values  string  `json:"values"`
	}
	if err := d.Rows("parameters", &params); err != nil {
		return err
	}
	for i, p := range params {
		if p.Slot == nil || p.Index == nil {
			return fmt.Errorf("parameters row %d: a slot and a record index", i+1)
		}
		x := param{Slot: *p.Slot, Subslot: 1, Index: *p.Index, Values: map[string]string{}}
		if p.Subslot != nil {
			x.Subslot = *p.Subslot
		}
		for _, part := range strings.Split(p.Values, ";") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return fmt.Errorf("parameters row %d: values %q: field=value, separated by semicolons", i+1, part)
			}
			x.Values[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		layout.Parameters = append(layout.Parameters, x)
	}
	if layout.DAP == "" && len(layout.Modules) == 0 && len(layout.Parameters) == 0 {
		return nil
	}
	b, err := json.Marshal(layout)
	if err != nil {
		return err
	}
	cfg["layout"] = b
	return nil
}
