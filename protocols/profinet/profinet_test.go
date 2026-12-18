// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/device"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/gsdml"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/model"
	"github.com/otfabric/go-profinet/netstack"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/vnet"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/profinetrpc"

	testrig "github.com/mod-bee/modbee-fabric/internal/rig"
)

// The rig's IO device's GSDML file (p-net's sample application): the tests lay a go-profinet IO device out from it,
// on a virtual network, and the driver connects to it as the rig's device.
// gsdmlFile is p-net's sample GSDML (RT-Labs, GPL-3.0 or commercial): in the platform's test rig, not carried here.
const gsdmlFile = "profinet/GSDML-V2.4-RT-Labs-P-Net-Sample-App-20220324.xml"

// The modules the tests plug: 8 bits in, 8 bits out, 8 bits each way with two parameter records, 8 bytes each way.
var modules = []SlotChoice{{Slot: 1, Module: "IDM_30"}, {Slot: 2, Module: "IDM_31"}, {Slot: 3, Module: "IDM_32"}, {Slot: 4, Module: "IDM_40"}}

type vnode struct {
	ep    *vnet.Endpoint
	mux   *l2.Mux
	stack *netstack.Stack
}

func newNode(t *testing.T, n *vnet.Network, last byte, ip string) *vnode {
	t.Helper()
	ep, err := n.NewEndpoint(vnet.EndpointConfig{MAC: ethernet.MAC{0x02, 0, 0, 0, 0, last}})
	if err != nil {
		t.Fatal(err)
	}
	mux := l2.NewMux(ep)
	st, err := netstack.New(mux, netstack.Config{Addr: netip.MustParseAddr(ip), Mask: netip.MustParseAddr("255.255.255.0")})
	if err != nil {
		t.Fatal(err)
	}
	return &vnode{ep: ep, mux: mux, stack: st}
}

func (v *vnode) close() { _ = v.stack.Close(); _ = v.mux.Close(); _ = v.ep.Close() }

type rig struct {
	proto   *Protocol
	model   *model.Device
	gw      *vnode // the gateway's interface, once a connection opened it
	dev     *device.Device
	node    *vnode
	gsdml   string
	network *vnet.Network
}

func suiteOf(ip string) dcp.IPSuite {
	return dcp.IPSuite{Addr: netip.MustParseAddr(ip), Mask: netip.MustParseAddr("255.255.255.0"), Gateway: netip.MustParseAddr("0.0.0.0")}
}

// newRig starts an IO device laid out by the GSDML file with the tests' modules, and a protocol whose interface
// "pn0" is the virtual network.
func newRig(t *testing.T) *rig {
	t.Helper()
	raw, err := os.ReadFile(testrig.File(t, gsdmlFile))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := gsdml.ParseBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := gsdml.NewConfiguration(doc, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range modules {
		if err := conf.Plug(m.Slot, m.Module); err != nil {
			t.Fatal(err)
		}
	}
	m, err := conf.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	network := vnet.New(1)
	t.Cleanup(func() { _ = network.Close() })
	dn := newNode(t, network, 10, "192.168.0.10")
	t.Cleanup(dn.close)
	dev, err := device.New(device.Config{Model: m, Mux: dn.mux, StationName: "pnet-dut", IP: suiteOf("192.168.0.10"), ListenPacket: dn.stack.ListenPacket,
		IM: device.IMData{IM1: pnio.IM1{TagFunction: "pump", TagLocation: "hall 1"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dev.Close() })
	r := &rig{model: m, dev: dev, node: dn, gsdml: string(raw), network: network}
	r.proto = newWith(func(iface string) (port, error) {
		r.gw = newNode(t, network, 1, "192.168.0.1")
		return port{mux: r.gw.mux, listen: r.gw.stack.ListenPacket, addr: netip.MustParseAddr("192.168.0.1"), mask: netip.MustParseAddr("255.255.255.0"), close: r.gw.close}, nil
	})
	return r
}

func (r *rig) config(t *testing.T, extra map[string]any) string {
	cfg := map[string]any{"interface": "pn0", "stationName": "pnet-dut", "gsdml": r.gsdml, "layout": Layout{Modules: modules}, "updateTimeMs": 4, "connectTimeoutMs": 10000}
	for k, v := range extra {
		cfg[k] = v
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (r *rig) dial(t *testing.T) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := r.proto.Dial(ctx, r.config(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func item(id uint32, addr string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
}

func readOne(t *testing.T, c *conn, it *pb.Item) *pb.Value {
	t.Helper()
	v, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	return v[0]
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5 s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCyclicData(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	if err := r.dev.SetInput(1, 1, []byte{0x5A}, pnio.IOxSGood); err != nil {
		t.Fatal(err)
	}
	in := item(1, "1.1/in/0", pb.WireType_UINT8)
	eventually(t, "input 0x5A", func() bool { v := readOne(t, c, in); return v.GetU() == 0x5A && v.GetQuality() == drv.QualityGood })
	// The input's provider status is its quality.
	_ = r.dev.SetInput(1, 1, []byte{0x5A}, pnio.IOxSBad)
	eventually(t, "input bad", func() bool { return readOne(t, c, in).GetQuality() == drv.QualityBad })
	if v := readOne(t, c, item(2, "1.1/iops", pb.WireType_BOOL)); v.GetB() {
		t.Fatalf("iops read %v, want false", v)
	}

	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(3, "2.1/out/0", pb.WireType_UINT8), Value: &pb.Value{V: &pb.Value_U{U: 0xA5}}}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("write: %v %v", st, err)
	}
	eventually(t, "output reaches the device", func() bool { out, _, ok := r.dev.Output(2, 1); return ok && bytes.Equal(out, []byte{0xA5}) })
	if v := readOne(t, c, item(4, "2.1/out/0", pb.WireType_UINT8)); v.GetU() != 0xA5 || v.GetQuality() != drv.QualityGood {
		t.Fatalf("output read back %v", v)
	}
	// A bit of a data item, read and written as bool with its bit index.
	bit := &pb.Item{ItemId: 7, Address: "2.1/out/0", WireType: pb.WireType_BOOL, BitIndex: 1}
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: bit, Value: &pb.Value{V: &pb.Value_B{B: false}}}}); !st[0].GetOk() {
		t.Fatalf("bit write: %v", st)
	}
	eventually(t, "bit 1 cleared", func() bool { out, _, _ := r.dev.Output(2, 1); return bytes.Equal(out, []byte{0xA5 &^ 2}) })
	if v := readOne(t, c, bit); v.GetB() {
		t.Fatalf("bit 1 reads %v after clearing it", v)
	}
	// Eight bytes each way: a byte offset with a wider wire type.
	_ = r.dev.SetInput(4, 1, []byte{0, 0, 0x12, 0x34, 0, 0, 0, 0}, pnio.IOxSGood)
	eventually(t, "a 16-bit number at byte 2", func() bool { return readOne(t, c, item(5, "4.1/in@2", pb.WireType_UINT16)).GetU() == 0x1234 })
	if v := readOne(t, c, item(6, "4.1/in", pb.WireType_STRING)); v.GetS() != "0000123400000000" {
		t.Fatalf("whole input as hex: %v", v)
	}
}

// The cyclic IO data is reported with the cycle that changes it, whatever the subscription's period: each new input
// comes within a few update times (4 ms), not at the period (10 s), at which a record is read.
func TestCyclicDataIsReportedWithTheCycle(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	if !c.Cyclic() {
		t.Fatal("not drv.Cyclic: the host would gather its reports")
	}
	got := make(chan *pb.Value, 64)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "1.1/in/0", pb.WireType_UINT8), item(2, "3.1/record/123", pb.WireType_UINT32)}, 10000,
		func(vals []*pb.Value) {
			for _, v := range vals {
				got <- v
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	records := 0
	for k := byte(1); k <= 5; k++ {
		if err := r.dev.SetInput(1, 1, []byte{k}, pnio.IOxSGood); err != nil {
			t.Fatal(err)
		}
		set := time.Now()
		for done := false; !done; {
			select {
			case v := <-got:
				switch {
				case v.GetItemId() == 2:
					records++
				case v.GetU() == uint64(k) && v.GetQuality() == drv.QualityGood:
					done = true
				}
			case <-time.After(time.Second):
				t.Fatalf("input %d not reported within 1 s of being set (the period is 10 s)", k)
			}
		}
		if took := time.Since(set); took > 500*time.Millisecond {
			t.Fatalf("input %d reported %v after it was set", k, took)
		}
	}
	if records != 1 {
		t.Fatalf("the record was reported %d times, want once (its period is 10 s)", records)
	}
}

func TestRecordsAndIM(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	ctx := context.Background()
	// The GSDML's default parameters were written at start-up: record 123 of slot 3 is 1.
	rec := item(1, "3.1/record/123", pb.WireType_UINT32)
	if v := readOne(t, c, rec); v.GetU() != 1 {
		t.Fatalf("record 123 read %v, want its default 1", v)
	}
	if st, _ := c.Write(ctx, []*pb.WriteItem{{Item: rec, Value: &pb.Value{V: &pb.Value_U{U: 42}}}}); !st[0].GetOk() {
		t.Fatalf("record write: %v", st)
	}
	if v := readOne(t, c, rec); v.GetU() != 42 {
		t.Fatalf("record 123 read %v after writing 42", v)
	}
	if v := readOne(t, c, item(2, "im0/orderId", pb.WireType_STRING)); v.GetS() == "" || v.GetQuality() != drv.QualityGood {
		t.Fatalf("I&M0 order id: %v", v)
	}
	fn := item(3, "im1/tagFunction", pb.WireType_STRING)
	if v := readOne(t, c, fn); v.GetS() != "pump" {
		t.Fatalf("I&M1 function: %v", v)
	}
	if st, _ := c.Write(ctx, []*pb.WriteItem{{Item: fn, Value: &pb.Value{V: &pb.Value_S{S: "valve"}}}}); !st[0].GetOk() {
		t.Fatalf("I&M1 write: %v", st)
	}
	if v := readOne(t, c, fn); v.GetS() != "valve" {
		t.Fatalf("I&M1 function after the write: %v", v)
	}
	if v := readOne(t, c, item(4, "im1/tagLocation", pb.WireType_STRING)); v.GetS() != "hall 1" {
		t.Fatalf("I&M1 location kept: %v", v)
	}
	if st, _ := c.Write(ctx, []*pb.WriteItem{{Item: item(5, "im0/orderId", pb.WireType_STRING), Value: &pb.Value{V: &pb.Value_S{S: "x"}}}}); st[0].GetOk() {
		t.Fatal("I&M0 written")
	}
	id, _ := c.Identity(ctx)
	if !strings.Contains(id, "pnet-dut") || !strings.Contains(id, "order") {
		t.Fatalf("identity %q", id)
	}
}

func TestAlarmsAndDiagnosis(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	got := make(chan []*pb.Value, 4)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "alarms", pb.WireType_JSON), item(2, "1.1/alarms", pb.WireType_JSON)}, 100,
		func(v []*pb.Value) { got <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	<-got // the current values (none yet)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.dev.SendAlarm(ctx, device.Alarm{Type: pnio.AlarmProcess, Slot: 1, Subslot: 1, HasItem: true, USI: 0x10, Data: []byte{7}}); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if len(v) != 2 || !strings.Contains(v[0].GetJson(), `"type":"Process"`) || !strings.Contains(v[0].GetJson(), `"data":"07"`) {
			t.Fatalf("alarm reported as %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no alarm reported")
	}
	if err := r.dev.AddDiagnosis(ctx, 4, 1, pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "diagnosis", func() bool {
		v := readOne(t, c, item(3, "4.1/diagnosis", pb.WireType_JSON))
		return strings.Contains(v.GetJson(), `"error":"line break"`)
	})
	if v := readOne(t, c, item(4, "1.1/diagnosis", pb.WireType_JSON)); v.GetJson() != "[]" {
		t.Fatalf("slot 1 diagnosis: %v", v.GetJson())
	}
}

func TestStationAndState(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	if v := readOne(t, c, item(1, "state", pb.WireType_STRING)); v.GetS() != "running" {
		t.Fatalf("state %v", v)
	}
	if v := readOne(t, c, item(2, "station/ip", pb.WireType_STRING)); v.GetS() != "192.168.0.10/24" {
		t.Fatalf("station ip %v", v)
	}
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(3, "station/signal", pb.WireType_BOOL), Value: &pb.Value{V: &pb.Value_B{B: true}}}}); !st[0].GetOk() {
		t.Fatalf("signal: %v", st)
	}
}

// A device that stops exchanging data fails the connection (its points then read as not connected until the host
// dials again).
// A device gone is a lost connection the controller recovers by itself: the loss is told (drv.Recoverer), the points
// are not good meanwhile, and the connection does not fail; a device back exchanges data again on the same connection.
func TestDeviceGone(t *testing.T) {
	for _, how := range []string{"closed", "silent"} {
		t.Run(how, func(t *testing.T) { deviceGone(t, how) })
	}
}

func deviceGone(t *testing.T, how string) {
	r := newRig(t)
	c := r.dial(t)
	eventually(t, "input frames", func() bool { return c.dev.Stats().Consumer.Received > 10 })
	if how == "closed" {
		_ = r.dev.Close()
	} else {
		r.node.ep.SetLinkUp(false) // the cable pulled: no abort, the watchdog finds it
	}
	select {
	case err := <-c.Recovering():
		if err == nil {
			t.Fatal("told back, not lost")
		}
		t.Logf("lost: %v", err)
	case err := <-c.Failed():
		t.Fatalf("the connection failed (%v) where the controller recovers it", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the loss was not told when the device went away")
	}
	if v := readOne(t, c, item(1, "1.1/in/0", pb.WireType_UINT8)); v.GetQuality() == drv.QualityGood {
		t.Fatalf("input read %v with the device gone", v)
	}
	if how == "closed" {
		return
	}
	r.node.ep.SetLinkUp(true)
	select {
	case err := <-c.Recovering():
		if err != nil {
			t.Fatalf("told lost again: %v", err)
		}
	case err := <-c.Failed():
		t.Fatalf("the connection failed (%v) where the controller recovers it", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the device back was not told")
	}
	before := c.dev.Stats().Consumer.Received
	eventually(t, "input frames again", func() bool { return c.dev.Stats().Consumer.Received > before+10 })
	if v := readOne(t, c, item(1, "1.1/in/0", pb.WireType_UINT8)); v.GetQuality() != drv.QualityGood {
		t.Fatalf("input read %v with the device back", v)
	}
}

func TestDialRefused(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.proto.Dial(ctx, r.config(t, map[string]any{"stationName": "nobody", "connectTimeoutMs": 1500})); err == nil {
		t.Fatal("a device nobody answers for connected")
	}
	if _, err := r.proto.Dial(ctx, r.config(t, map[string]any{"layout": Layout{Modules: []SlotChoice{{Slot: 9, Module: "IDM_30"}}}})); err == nil ||
		!strings.Contains(err.Error(), "slot 9") {
		t.Fatalf("a slot the DAP does not have: %v", err)
	}
	if _, err := r.proto.Dial(ctx, r.config(t, map[string]any{"gsdml": "<x/>"})); err == nil {
		t.Fatal("a file that is no GSDML loaded")
	}
}

func TestBrowseModel(t *testing.T) {
	r := newRig(t)
	var nodes []*pb.BrowseNode
	send := func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil }
	handled, err := r.proto.BrowseModel(context.Background(), r.config(t, nil), &pb.BrowseRequest{From: "3.1"}, send)
	if !handled || err != nil {
		t.Fatalf("browse: %v %v", handled, err)
	}
	var addrs []string
	for _, n := range nodes {
		addrs = append(addrs, n.GetAddress())
	}
	for _, want := range []string{"3.1/in/0", "3.1/out/0", "3.1/iops", "3.1/iocs", "3.1/record/0x7b", "3.1/record/0x7c", "3.1/alarms"} {
		if !strings.Contains(strings.Join(addrs, " ")+" ", want+" ") {
			t.Fatalf("browse of 3.1 lacks %s: %v", want, addrs)
		}
	}
	if nodes[0].GetValueTexts().GetMode() != "bits" || len(nodes[0].GetValueTexts().GetEntries()) != 8 {
		t.Fatalf("the input's bits are not named: %v", nodes[0])
	}
}

func TestDiscover(t *testing.T) {
	r := newRig(t)
	var found []*pb.DiscoveredDevice
	err := r.proto.Discover(context.Background(), &pb.DiscoverRequest{ConfigJson: `{"interface":"pn0","waitMs":500}`},
		func(d *pb.DiscoveredDevice) error { found = append(found, d); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].GetName() != "pnet-dut" || !strings.Contains(found[0].GetConfigJson(), `"ip":"192.168.0.10/24"`) {
		t.Fatalf("found %v", found)
	}
}

// The gateway as IO controller and as IO device (its PROFINET server) on one interface, both on UDP 34964: the device's
// own controller finds it by DCP and connects to it there while the connection's cyclic data keeps flowing.
func TestBothRolesOnOneInterface(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	if c.node.ctrl == nil || r.gw == nil {
		t.Fatal("no IO controller on the interface")
	}
	echo := func(v byte) {
		t.Helper()
		_ = r.dev.SetInput(1, 1, []byte{v}, pnio.IOxSGood)
		eventually(t, "the connection's input", func() bool { return readOne(t, c, item(1, "1.1/in/0", pb.WireType_UINT8)).GetU() == uint64(v) })
	}
	echo(0x11)
	rpcPort := &profinetrpc.Endpoint{Mux: r.gw.mux, Addr: netip.MustParseAddr("192.168.0.1"), Mask: netip.MustParseAddr("255.255.255.0"),
		Listen: r.gw.stack.ListenPacket, Role: profinetrpc.Device}
	gw, err := device.New(device.Config{Model: r.model, Mux: r.gw.mux, StationName: "modbee-gw", IP: suiteOf("192.168.0.1"), ListenPacket: rpcPort.ListenPacket})
	if err != nil {
		t.Fatalf("the gateway's IO device beside its IO controller: %v", err)
	}
	defer gw.Close()
	if err := gw.SetInput(1, 1, []byte{0x42}, pnio.IOxSGood); err != nil {
		t.Fatal(err)
	}
	plc := newNode(t, r.network, 2, "192.168.0.2")
	defer plc.close()
	ctrl, err := controller.New(controller.Config{Mux: plc.mux, ListenPacket: plc.stack.ListenPacket, StationName: "plc-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	d, err := ctrl.AddDevice(controller.DeviceConfig{StationName: "modbee-gw", Model: r.model})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.WaitState(ctx, controller.StateRunning); err != nil {
		t.Fatalf("the gateway's IO device, found by DCP, did not connect: %v", err)
	}
	eventually(t, "the gateway's IO device's input", func() bool { in, _, ok := d.Input(1, 1); return ok && bytes.Equal(in, []byte{0x42}) })
	echo(0x22)
}

// The application's STOP (driver.Runner): the output frames say STOP and the outputs are bad, so the device applies
// its substitute values; RUN sends the outputs given again. A connection dialled while the application stops starts so.
func TestApplicationStop(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "2.1/out/0", pb.WireType_UINT8), Value: &pb.Value{V: &pb.Value_U{U: 0xA5}}}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("write: %v %v", st, err)
	}
	seen := func(what string, run bool, iops uint8) {
		t.Helper()
		eventually(t, what, func() bool {
			ars := r.dev.ARs()
			out, s, _ := r.dev.Output(2, 1)
			return len(ars) == 1 && ars[0].OutputStatus.Valid() && ars[0].OutputStatus.Running() == run && s == iops && (!run || bytes.Equal(out, []byte{0xA5}))
		})
	}
	seen("RUN", true, pnio.IOxSGood)
	c.SetRun(false)
	seen("STOP", false, pnio.IOxSBad)
	c.SetRun(true)
	seen("RUN again", true, pnio.IOxSGood)
	_ = c.Close()
	eventually(t, "released", func() bool { return len(r.dev.ARs()) == 0 })

	ctx, cancel := context.WithTimeout(drv.WithAppStopped(context.Background()), 20*time.Second)
	defer cancel()
	d, err := r.proto.Dial(ctx, r.config(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	eventually(t, "dialled in STOP", func() bool {
		ars := r.dev.ARs()
		_, s, _ := r.dev.Output(2, 1)
		// frames came (valid, primary), saying STOP
		return len(ars) == 1 && ars[0].OutputStatus.Valid() && !ars[0].OutputStatus.Running() && s == pnio.IOxSBad
	})
}
