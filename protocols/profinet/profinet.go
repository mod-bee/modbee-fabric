// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package profinet is the gateway's PROFINET IO controller (connection type profinet), on go-profinet: one IO device
// per connection, found by DCP on a network interface and laid out by its GSDML file, its submodules' cyclic IO data
// as points (IOPS and IOCS as their quality), its records, I&M, diagnosis and alarms, and DCP's name, address and
// signal. A device that stops exchanging data is a failed connection and its points read as not connected.
package profinet

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/pnio"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type Protocol struct {
	nodes *nodes
}

func New() *Protocol { return &Protocol{nodes: &nodes{}} }

// newWith is a protocol on interfaces this opener opens (tests: a virtual network).
func newWith(open opener) *Protocol { return &Protocol{nodes: &nodes{open: open}} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "profinet", Label: "PROFINET IO", Operations: []string{"read", "write", "subscribe", "browse", "discover", "test"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("a PROFINET point is one value (a submodule's whole data is read as bytes)")
	}
	if !slices.Contains(a.wires(), it.GetWireType()) {
		return "", fmt.Errorf("%s is not read as %s", a.key(), strings.ToLower(it.GetWireType().String()))
	}
	return a.key(), nil
}

func (p *Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	c, err := configOf(configJSON)
	if err != nil {
		return nil, err
	}
	l, err := load(c)
	if err != nil {
		return nil, err
	}
	suite, _ := c.suite()
	n, err := p.nodes.acquire(c.Interface)
	if err != nil {
		return nil, err
	}
	cn := &conn{cfg: c, layout: l, node: n, told: make(chan struct{}), release: func() { p.nodes.release(c.Interface, n) }, outputs: map[slotSub][]byte{},
		failed: make(chan error, 1), recov: make(chan error, 1), alarmSubs: map[int]func(map[string]any){}}
	if c.MAC != "" {
		if err := cn.name(ctx); err != nil {
			cn.release()
			return nil, err
		}
	}
	rtClass := pnio.RTClass(0)
	if c.Startup == "advanced" {
		rtClass = pnio.RTClass2
	}
	d, err := n.ctrl.AddDevice(controller.DeviceConfig{
		StationName: c.StationName, Model: l.model, IP: suite, AssignIP: !suite.IsZero() && c.assignIP(), PermanentIP: c.Permanent,
		SendClockFactor: sendClock1ms, ReductionRatio: c.reductionRatio(), WatchdogFactor: c.watchdog(), DataHoldFactor: c.dataHold(),
		Advanced: c.Startup == "advanced", RTClass: rtClass, RejectDCPSet: c.RejectDCPSet, RPCTimeout: c.timeout(), Parameters: l.params,
		OnAlarm: cn.alarm, OnState: cn.state, OnInput: cn.changed,
	})
	if err != nil {
		cn.release()
		return nil, fmt.Errorf("device %s: %w", c.StationName, err)
	}
	cn.dev = d
	if drv.AppStopped(ctx) {
		d.SetRun(false) // the application stops: its outputs bad from the first frame (SetRun)
	}
	wctx, cancel := context.WithTimeout(ctx, c.connectTimeout())
	defer cancel()
	if err := d.WaitState(wctx, controller.StateRunning); err != nil {
		why := err
		if _, last := d.State(); last != nil {
			why = last
		}
		_ = cn.Close()
		return nil, fmt.Errorf("device %s on %s did not start exchanging data: %w", c.StationName, c.Interface, why)
	}
	for _, at := range l.order {
		if s := l.subs[at]; s.outLen > 0 {
			cn.outputs[at] = make([]byte, s.outLen)
			_ = d.SetOutput(at.slot, at.subslot, cn.outputs[at], pnio.IOxSGood)
		}
	}
	cn.mu.Lock()
	cn.up = true
	cn.mu.Unlock()
	return cn, nil
}

type conn struct {
	cfg     Config
	layout  *layout
	node    *node
	dev     *controller.Device
	release func()

	mu        sync.Mutex
	up        bool
	outputs   map[slotSub][]byte // what the gateway sends each output submodule
	lastAlarm map[string]map[string]any
	alarmSubs map[int]func(map[string]any)
	// told is closed, and made again, at each alarm and each change of state: what they change (the diagnosis, the
	// state, the module difference) is read again then.
	told    chan struct{}
	nextSub int

	failed    chan error
	failOnce  sync.Once
	closeOnce sync.Once
	// recov is the latest loss of data exchange, or nil once it is back (drv.Recoverer); lost says which was told.
	recov chan error
	lost  bool

	evMu sync.Mutex
	next chan struct{} // closed at the next change of the cyclic IO data (cyclic.go)
}

// name gives the device at the connection's MAC address its station name (a permanent or temporary DCP Set), unless
// it has it already.
func (c *conn) name(ctx context.Context) error {
	mac, _ := c.cfg.mac()
	cl := c.node.ctrl.DCP()
	tctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	id, err := cl.GetIdentity(tctx, mac)
	if err != nil {
		return fmt.Errorf("no PROFINET device answers at %s on %s: %w", mac, c.cfg.Interface, err)
	}
	if id.NameOfStation == c.cfg.StationName {
		return nil
	}
	if err := cl.SetName(tctx, mac, c.cfg.StationName, c.cfg.Permanent); err != nil {
		return fmt.Errorf("naming the device at %s %q: %w", mac, c.cfg.StationName, err)
	}
	return nil
}

// state: once the device has run, leaving Running is a lost connection that the controller recovers by itself, as an
// IO controller does: it connects the device again (backing off from 200 ms to 10 s) with the outputs the gateway gave,
// and the points are not connected meanwhile (drv.Recoverer). The device stopped (closed) fails it.
func (c *conn) state(from, to controller.State, err error) {
	c.changed()
	c.tell()
	c.mu.Lock()
	up := c.up
	c.mu.Unlock()
	switch {
	case !up:
	case to == controller.StateStopped:
		if err == nil {
			err = fmt.Errorf("device %s stopped", c.cfg.StationName)
		}
		c.failOnce.Do(func() { c.failed <- err })
	case to == controller.StateRunning:
		c.recovering(nil)
	case from == controller.StateRunning:
		if err == nil {
			err = fmt.Errorf("device %s left data exchange (%s)", c.cfg.StationName, to)
		}
		c.recovering(fmt.Errorf("%w: connecting it again", err))
	}
}

// recovering passes a loss (err) or a return (nil) on, when it changes; only the latest waits. It never blocks: the
// controller calls state from its own goroutine.
func (c *conn) recovering(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lost == (err != nil) {
		return
	}
	c.lost = err != nil
	select {
	case <-c.recov:
	default:
	}
	c.recov <- err
}

// Recovering: data exchange lost and being connected again by the controller, and back (drv.Recoverer).
func (c *conn) Recovering() <-chan error { return c.recov }

// Failed: the device stopped exchanging data (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

// SetRun: the application (the PLC program) went to RUN or STOP. In STOP the output frames say so (ProviderState STOP)
// and every output is bad (IOPS), so the device applies its substitute values, as an IO controller's application stop
// does; the outputs given are kept and go again on RUN.
func (c *conn) SetRun(run bool) { c.dev.SetRun(run) }

func (c *conn) alarm(e controller.AlarmEvent) {
	a := alarmOf(e.Notification, e.Received)
	c.mu.Lock()
	if c.lastAlarm == nil {
		c.lastAlarm = map[string]map[string]any{}
	}
	c.lastAlarm[""] = a
	c.lastAlarm[slotSub{e.Notification.Slot, e.Notification.Subslot}.String()] = a
	subs := make([]func(map[string]any), 0, len(c.alarmSubs))
	for _, f := range c.alarmSubs {
		subs = append(subs, f)
	}
	c.mu.Unlock()
	for _, f := range subs {
		f(a)
	}
	c.tell()
}

// tell wakes the subscriptions that read again at each alarm and change of state.
func (c *conn) tell() {
	c.mu.Lock()
	close(c.told)
	c.told = make(chan struct{})
	c.mu.Unlock()
}

// WritesAlone: a bit addressed as one is written alone, or refused (drv.AloneWriter); an output keeps its other bits as the gateway sends them already, each cycle.
func (c *conn) WritesAlone() {}

func (c *conn) Close() error {
	c.closeOnce.Do(func() {
		if c.dev != nil {
			_ = c.dev.Close()
		}
		c.release()
	})
	return nil
}

func (c *conn) running() bool {
	st, _ := c.dev.State()
	return st == controller.StateRunning
}

func (c *conn) Identity(ctx context.Context) (string, error) {
	im, err := c.dev.ReadIM0(ctx)
	id := c.layout.model.Identity
	vendor, device := fmt.Sprintf("0x%04X", id.VendorID), fmt.Sprintf("0x%04X", id.DeviceID)
	parts := []drv.Words{drv.Say("{station}, vendor {vendor} device {device}", "station", c.cfg.StationName, "vendor", vendor, "device", device)}
	if id.TypeOfStation != "" {
		parts[0] = drv.Say("{station}, vendor {vendor} device {device}, {type}", "station", c.cfg.StationName, "vendor", vendor, "device", device, "type", id.TypeOfStation)
	}
	if err == nil {
		if s := strings.TrimSpace(im.SerialNumber); s != "" {
			parts = append(parts, drv.Say("order {order}, serial {serial}, software {software}", "order", strings.TrimSpace(im.OrderID), "serial", s, "software", im.SoftwareRevision.String()))
		} else {
			parts = append(parts, drv.Say("order {order}, software {software}", "order", strings.TrimSpace(im.OrderID), "software", im.SoftwareRevision.String()))
		}
	}
	parts = append(parts, drv.Say("MAC {mac}, IP {ip}", "mac", c.dev.MAC().String(), "ip", c.dev.IP().Addr.String()))
	return drv.Identified(ctx, parts...), nil
}

func nowMs() int64 { return time.Now().UnixMilli() }

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	running := c.running()
	for i, it := range items {
		out[i] = c.read(ctx, it, running)
	}
	return out, nil
}

// read is one point: from the last cycle (IO data, IOPS, IOCS), by a record read (records, I&M, diagnosis) or the
// connection's own (alarms, state, statistics, DCP).
func (c *conn) read(ctx context.Context, it *pb.Item, running bool) *pb.Value {
	id, now := it.GetItemId(), nowMs()
	a, err := parse(it.GetAddress())
	if err != nil {
		return drv.Bad(id, drv.QualityBad, now)
	}
	switch a.kind {
	case kindState:
		st, _ := c.dev.State()
		return drv.ToValue(id, strings.ToLower(st.String()), now)
	case kindStatistics:
		return drv.ToValue(id, c.dev.Stats(), now)
	case kindAlarms:
		c.mu.Lock()
		defer c.mu.Unlock()
		key := ""
		if a.hasAt {
			key = a.at.String()
		}
		if e, ok := c.lastAlarm[key]; ok {
			return drv.ToValue(id, e, now)
		}
		return &pb.Value{ItemId: id, V: &pb.Value_Json{Json: "null"}, Quality: drv.QualityGood, SourceTsMs: now}
	case kindStation:
		switch a.field {
		case "name":
			return drv.ToValue(id, c.dev.Name(), now)
		case "ip":
			return drv.ToValue(id, suiteText(c.dev.IP()), now)
		case "mac":
			return drv.ToValue(id, c.dev.MAC().String(), now)
		}
		return drv.ToValue(id, false, now)
	}
	if !running {
		return drv.Bad(id, drv.QualityNotConnected, now)
	}
	v, q, err := c.readRunning(ctx, it, a)
	if err != nil {
		return drv.Bad(id, drv.QualityBad, now)
	}
	out := drv.ToValue(id, v, now)
	if out.GetQuality() == drv.QualityGood {
		out.Quality = q
	}
	return out
}

func (c *conn) readRunning(ctx context.Context, it *pb.Item, a address) (any, uint32, error) {
	switch a.kind {
	case kindIn, kindOut, kindIOPS, kindIOCS:
		return c.readIO(it, a)
	case kindModuleDiff:
		diff := c.dev.ModuleDiff()
		if diff == nil {
			return []any{}, drv.QualityGood, nil
		}
		return diff, drv.QualityGood, nil
	case kindDiagnosis:
		rctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
		defer cancel()
		ds, err := c.dev.ReadDiagnosis(rctx)
		if err != nil {
			return nil, 0, err
		}
		var at *slotSub
		if a.hasAt {
			at = &a.at
		}
		return diagnosisOf(ds, at), drv.QualityGood, nil
	case kindRecord:
		data, err := c.readRecord(ctx, a.at, a.index)
		if err != nil {
			return nil, 0, err
		}
		v, err := decode(it, data, "")
		return v, drv.QualityGood, err
	case kindIM:
		at := c.layout.dap()
		if a.hasAt {
			at = a.at
		}
		data, err := c.readRecord(ctx, at, imIndex(a.im))
		if err != nil {
			return nil, 0, err
		}
		fields, err := imOf(a.im, data)
		if err != nil {
			return nil, 0, err
		}
		if a.field == "" {
			return fields, drv.QualityGood, nil
		}
		return fields[a.field], drv.QualityGood, nil
	}
	return nil, 0, fmt.Errorf("%s is not read", a.key())
}

func (c *conn) readRecord(ctx context.Context, at slotSub, index uint16) ([]byte, error) {
	rctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	api := uint32(0)
	if s, ok := c.layout.subs[at]; ok {
		api = s.api
	}
	return c.dev.ReadRecord(rctx, controller.Record{API: api, Slot: at.slot, Subslot: at.subslot, Index: pnio.Index(index)}, 0)
}

// readIO reads a submodule's cyclic data: inputs as the device last sent them (its IOPS the quality), outputs as the
// gateway sends them (the device's IOCS the quality).
func (c *conn) readIO(it *pb.Item, a address) (any, uint32, error) {
	s, err := c.layout.sub(a.at)
	if err != nil {
		return nil, 0, err
	}
	var data []byte
	var status uint8
	if a.kind == kindIn || a.kind == kindIOPS {
		if s.inLen == 0 && a.kind == kindIn {
			return nil, 0, fmt.Errorf("%s has no input data", a.at)
		}
		d, iops, ok := c.dev.Input(a.at.slot, a.at.subslot)
		if !ok {
			return nil, 0, fmt.Errorf("%s: no input data yet", a.at)
		}
		data, status = d, iops
	} else {
		if s.outLen == 0 && a.kind == kindOut {
			return nil, 0, fmt.Errorf("%s has no output data", a.at)
		}
		iocs, ok := c.dev.ConsumerStatus(a.at.slot, a.at.subslot)
		if !ok {
			return nil, 0, fmt.Errorf("%s: no consumer status yet", a.at)
		}
		c.mu.Lock()
		data = append([]byte(nil), c.outputs[a.at]...)
		c.mu.Unlock()
		status = iocs
	}
	q := uint32(drv.QualityGood)
	if status&pnio.IOxSGood == 0 {
		q = drv.QualityBad
	}
	switch a.kind {
	case kindIOPS, kindIOCS:
		if it.GetWireType() == pb.WireType_BOOL {
			return status&pnio.IOxSGood != 0, drv.QualityGood, nil
		}
		return uint64(status), drv.QualityGood, nil
	}
	b, dataType, err := s.slice(a, data, it)
	if err != nil {
		return nil, 0, err
	}
	if bit := int(it.GetBitIndex()); it.GetWireType() == pb.WireType_BOOL && bit >= 0 {
		i, mask, err := bitOf(b, bit)
		if err != nil {
			return nil, 0, err
		}
		return b[i]&mask != 0, q, nil
	}
	v, err := decode(it, b, dataType)
	return v, q, err
}

// bitOf is where bit n of a big-endian number (a data item, or bytes from an offset) lies: its byte and mask.
func bitOf(b []byte, n int) (int, byte, error) {
	if n >= len(b)*8 {
		return 0, 0, fmt.Errorf("bit %d lies past %d bytes", n, len(b))
	}
	return len(b) - 1 - n/8, 1 << (n % 8), nil
}

// slice is the bytes a point reads of a submodule's data: a data item's, those from a byte offset (as many as its
// wire type or string length takes), or all of them.
func (s *submod) slice(a address, data []byte, it *pb.Item) ([]byte, string, error) {
	items := s.in
	if a.kind == kindOut {
		items = s.out
	}
	switch {
	case a.item >= 0:
		if a.item >= len(items) {
			return nil, "", fmt.Errorf("%s has %d data items", a.at, len(items))
		}
		d := items[a.item]
		if d.offset+d.size > len(data) {
			return nil, "", fmt.Errorf("%s: data item %d lies past its %d bytes", a.at, a.item, len(data))
		}
		return data[d.offset : d.offset+d.size], d.dataType, nil
	case a.byte >= 0:
		n := drv.Size(it.GetWireType())
		if n == 0 {
			n = int(it.GetStringLength())
			if n == 0 {
				n = len(data) - a.byte
			}
		}
		if a.byte+n > len(data) {
			return nil, "", fmt.Errorf("%s: %d bytes from byte %d lie past its %d bytes", a.at, n, a.byte, len(data))
		}
		return data[a.byte : a.byte+n], "", nil
	}
	return data, "", nil
}

func suiteText(s dcp.IPSuite) string {
	if s.IsZero() {
		return ""
	}
	bits := 0
	if s.Mask.IsValid() {
		m := s.Mask.As4()
		for _, b := range m {
			for ; b != 0; b <<= 1 {
				bits++
			}
		}
	}
	out := fmt.Sprintf("%s/%d", s.Addr, bits)
	if s.Gateway.IsValid() && !s.Gateway.IsUnspecified() {
		out += " " + s.Gateway.String()
	}
	return out
}

// parseSuite reads an address as station/ip writes it: "192.168.0.10/24", with a gateway after a space.
func parseSuite(s string) (dcp.IPSuite, error) {
	ip, gw, _ := strings.Cut(strings.TrimSpace(s), " ")
	c := Config{IP: ip, Gateway: strings.TrimSpace(gw)}
	if !strings.Contains(ip, "/") {
		return dcp.IPSuite{}, fmt.Errorf("%q: write the address with its prefix length, 192.168.0.10/24 (a gateway after a space)", s)
	}
	suite, err := c.suite()
	if err == nil && suite.Addr == (netip.Addr{}) {
		err = errors.New("no address")
	}
	return suite, err
}
