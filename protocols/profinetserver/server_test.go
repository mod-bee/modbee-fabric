// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinetserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/gsdml"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/netstack"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/vnet"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type fakeCore struct {
	mu       sync.Mutex
	writes   []string
	refuse   bool
	failNext int   // writes that fail before they succeed again (a device that does not answer)
	failWith error // how they fail (nil: errNoAnswer)
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, client string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, tagID+"="+fmt.Sprint(v)+" by "+client)
	if f.refuse {
		return errRefused
	}
	if f.failNext > 0 {
		f.failNext--
		if f.failWith != nil {
			return f.failWith
		}
		return errNoAnswer
	}
	return nil
}

// errRefused is core's refusal: the same write is refused again.
var errRefused = &northbound.Error{Status: 400, Message: "This tag is read-only."}

var errNoAnswer = errors.New("the device did not answer")

func (f *fakeCore) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

type vnode struct {
	mux   *l2.Mux
	stack *netstack.Stack
	close func()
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
	return &vnode{mux: mux, stack: st, close: func() { _ = st.Close(); _ = mux.Close(); _ = ep.Close() }}
}

var testMap = Config{Version: 1, StationName: "modbee-gw", VendorID: 0xF000, DeviceID: 1, Points: []Point{
	{TagID: "speed", Path: "Pump/speed", DataType: "float", Slot: 1, Subslot: 1, Direction: "input", PNType: "Float32"},
	{TagID: "count", Path: "Pump/count", DataType: "int", Slot: 1, Subslot: 2, Direction: "input", PNType: "Unsigned16"},
	{TagID: "run", Path: "Pump/run", DataType: "bool", Slot: 2, Subslot: 1, Direction: "output", PNType: "Boolean"},
	{TagID: "setpoint", Path: "Pump/setpoint", DataType: "int", Slot: 2, Subslot: 2, Direction: "output", PNType: "Integer32"},
}}

// A go-profinet IO controller, laid out by the GSDML file the server wrote, exchanges data with it on a virtual
// network: the inputs carry the live values with their quality as IOPS, the outputs reach core's write path.
func TestTheServerAsAControllerSeesIt(t *testing.T) {
	network := vnet.New(1)
	defer network.Close()
	dn := newNode(t, network, 10, "192.168.0.10")
	defer dn.close()
	core := &fakeCore{}
	file := filepath.Join(t.TempDir(), "gsdml.xml")
	suite := dcp.IPSuite{Addr: netip.MustParseAddr("192.168.0.10"), Mask: netip.MustParseAddr("255.255.255.0"), Gateway: netip.MustParseAddr("0.0.0.0")}
	s := New(core, Port{Mux: dn.mux, Listen: dn.stack.ListenPacket, IP: suite, Close: func() {}}, file, "1.2.3", t.Logf)
	if err := s.SetConfig(testMap); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	s.SetValues([]northbound.Value{{ID: "speed", V: 12.5, Q: 192}, {ID: "count", V: float64(7), Q: 192}})

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := gsdml.ParseBytes(raw)
	if err != nil {
		t.Fatalf("the server's GSDML file: %v", err)
	}
	if !strings.Contains(string(raw), `DataType="Float32"`) || !strings.Contains(string(raw), `DataType="Integer32"`) {
		t.Fatal("the GSDML file's data items are not typed")
	}
	conf, err := gsdml.NewConfiguration(doc, "")
	if err != nil {
		t.Fatal(err)
	}
	// The file plugs the map's modules where the server has them: its default configuration is the device.
	m, err := conf.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Slots) != 2 {
		t.Fatalf("the GSDML file's default configuration plugs %d slots", len(m.Slots))
	}
	cn := newNode(t, network, 1, "192.168.0.1")
	defer cn.close()
	ctrl, err := controller.New(controller.Config{Mux: cn.mux, ListenPacket: cn.stack.ListenPacket, StationName: "plc-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	d, err := ctrl.AddDevice(controller.DeviceConfig{StationName: "modbee-gw", Model: m})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	if err := d.WaitState(wctx, controller.StateRunning); err != nil {
		t.Fatalf("the controller did not connect: %v", err)
	}
	if diff := d.ModuleDiff(); diff != nil && len(diff.APIs) > 0 {
		t.Fatalf("module differences: %+v", diff)
	}
	eventually(t, "the live speed", func() bool {
		in, iops, ok := d.Input(1, 1)
		return ok && iops == pnio.IOxSGood && len(in) == 4 && math.Float32frombits(binary.BigEndian.Uint32(in)) == 12.5
	})
	if in, _, _ := d.Input(1, 2); !bytes.Equal(in, []byte{0, 7}) {
		t.Fatalf("count reads % x", in)
	}
	// A bad value is a bad IOPS.
	s.SetValues([]northbound.Value{{ID: "count", V: float64(7), Q: 512}})
	eventually(t, "count's IOPS bad", func() bool { _, iops, _ := d.Input(1, 2); return iops == pnio.IOxSBad })

	_ = d.SetOutput(2, 1, []byte{1}, pnio.IOxSGood)
	_ = d.SetOutput(2, 2, []byte{0xFF, 0xFF, 0xFF, 0xFE}, pnio.IOxSGood)
	eventually(t, "the outputs written through core", func() bool {
		w := strings.Join(core.got(), "; ")
		return strings.Contains(w, "run=true by plc-1") && strings.Contains(w, "setpoint=-2 by plc-1")
	})
	n := len(core.got())
	time.Sleep(100 * time.Millisecond)
	if len(core.got()) != n {
		t.Fatalf("an unchanged output was written again: %v", core.got())
	}
	st := s.Status()
	if len(st.Clients) != 1 || !strings.Contains(st.Clients[0].Address, "plc-1") || st.StationName != "modbee-gw" || !strings.HasPrefix(st.GSDMLFile, "GSDML-") {
		t.Fatalf("status %+v", st)
	}

	// A changed map starts the device again: the controller's AR ends.
	next := testMap
	next.Version = 2
	next.Points = append(append([]Point(nil), testMap.Points...), Point{TagID: "temp", Path: "Pump/temp", DataType: "float", Slot: 3, Subslot: 1, Direction: "input", PNType: "Float64"})
	if err := s.SetConfig(next); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the controller left", func() bool { st, _ := d.State(); return st != controller.StateRunning })
}

func TestTheMapIsChecked(t *testing.T) {
	for _, bad := range []Config{
		{StationName: "Bad Name!"},
		{StationName: "gw", Points: []Point{{Path: "a", Slot: 0, Subslot: 1, Direction: "input", PNType: "Float32"}}},
		{StationName: "gw", Points: []Point{{Path: "a", Slot: 1, Subslot: 1, Direction: "input", PNType: "Float16"}}},
		{StationName: "gw", Points: []Point{{Path: "a", Slot: 1, Subslot: 1, Direction: "input", PNType: "Float32"}, {Path: "b", Slot: 1, Subslot: 1, Direction: "input", PNType: "Float32"}}},
		{StationName: "gw", Points: []Point{{Path: "a", Slot: 1, Subslot: 1, Direction: "input", PNType: "Float32"}, {Path: "b", Slot: 1, Subslot: 2, Direction: "output", PNType: "Float32"}}},
	} {
		if err := bad.check(); err == nil {
			t.Errorf("%+v taken", bad)
		}
	}
	if _, err := encode("Unsigned8", 300.0); err == nil {
		t.Error("300 taken as an Unsigned8")
	}
	if b, err := encode("Integer16", -2.0); err != nil || !bytes.Equal(b, []byte{0xFF, 0xFE}) {
		t.Errorf("-2 as Integer16: % x %v", b, err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5 s", what)
		}
	}
}

// A controller's new output reaches core when its frame arrives (go-profinet's OnOutput), not at a period of ours:
// each of five within the 2 ms cycles, and nothing is written again while the outputs stay the same.
func TestTheOutputsAreTakenWhenAFrameChangesThem(t *testing.T) {
	network := vnet.New(1)
	defer network.Close()
	dn := newNode(t, network, 10, "192.168.0.10")
	defer dn.close()
	core := &fakeCore{}
	file := filepath.Join(t.TempDir(), "gsdml.xml")
	suite := dcp.IPSuite{Addr: netip.MustParseAddr("192.168.0.10"), Mask: netip.MustParseAddr("255.255.255.0"), Gateway: netip.MustParseAddr("0.0.0.0")}
	s := New(core, Port{Mux: dn.mux, Listen: dn.stack.ListenPacket, IP: suite, Close: func() {}}, file, "1.2.3", t.Logf)
	if err := s.SetConfig(testMap); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	raw, err := os.ReadFile(file)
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
	m, err := conf.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	cn := newNode(t, network, 1, "192.168.0.1")
	defer cn.close()
	ctrl, err := controller.New(controller.Config{Mux: cn.mux, ListenPacket: cn.stack.ListenPacket, StationName: "plc-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	d, err := ctrl.AddDevice(controller.DeviceConfig{StationName: "modbee-gw", Model: m, SendClockFactor: 32, ReductionRatio: 2})
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	if err := d.WaitState(wctx, controller.StateRunning); err != nil {
		t.Fatalf("the controller did not connect: %v", err)
	}
	for k := int32(1); k <= 5; k++ {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(k))
		_ = d.SetOutput(2, 2, b, pnio.IOxSGood)
		eventually(t, fmt.Sprintf("setpoint %d through core", k), func() bool {
			return strings.Contains(strings.Join(core.got(), "; "), fmt.Sprintf("setpoint=%d by plc-1", k))
		})
	}
	n := len(core.got())
	time.Sleep(100 * time.Millisecond)
	if again := core.got()[n:]; len(again) != 0 {
		t.Fatalf("written again with no new output: %v", again)
	}
	// A write core does not take (its device does not answer) is tried again while the controller sends the same
	// output, until core takes it; then nothing more.
	core.mu.Lock()
	core.failNext = 2
	core.mu.Unlock()
	_ = d.SetOutput(2, 2, []byte{0, 0, 0, 7}, pnio.IOxSGood)
	sevens := func() int { return strings.Count(strings.Join(core.got(), "; "), "setpoint=7 by plc-1") }
	eventually(t, "setpoint 7 tried until core takes it", func() bool { return sevens() == 3 })
	time.Sleep(1500 * time.Millisecond)
	if k := sevens(); k != 3 {
		t.Fatalf("setpoint 7 written %d times, not 3 (two failed, one taken)", k)
	}
	// A write core refuses (a 4xx: the tag is read only) is tried once and counted once while the controller sends
	// the same output; the next value is written as usual.
	count := func(v int) int {
		return strings.Count(strings.Join(core.got(), "; "), fmt.Sprintf("setpoint=%d by plc-1", v))
	}
	before := s.Status().Exceptions
	core.mu.Lock()
	core.refuse = true
	core.mu.Unlock()
	_ = d.SetOutput(2, 2, []byte{0, 0, 0, 8}, pnio.IOxSGood)
	eventually(t, "setpoint 8 to core", func() bool { return count(8) == 1 })
	time.Sleep(1500 * time.Millisecond)
	if k, e := count(8), s.Status().Exceptions-before; k != 1 || e != 1 {
		t.Fatalf("setpoint 8 refused: written %d times, %d exceptions; want 1 and 1", k, e)
	}
	core.mu.Lock()
	core.refuse = false
	core.mu.Unlock()
	_ = d.SetOutput(2, 2, []byte{0, 0, 0, 9}, pnio.IOxSGood)
	eventually(t, "setpoint 9 after the refusal", func() bool { return count(9) == 1 })
	// One core could not take then (a 503) is tried again, as one that did not reach it.
	core.mu.Lock()
	core.failNext, core.failWith = 1, &northbound.Error{Status: 503, Message: "busy"}
	core.mu.Unlock()
	_ = d.SetOutput(2, 2, []byte{0, 0, 0, 10}, pnio.IOxSGood)
	eventually(t, "setpoint 10 tried until core takes it", func() bool { return count(10) == 2 })
	time.Sleep(1500 * time.Millisecond)
	if k := count(10); k != 2 {
		t.Fatalf("setpoint 10 written %d times, not 2 (one failed, one taken)", k)
	}
}

// The controller as the program sees it: connected and running while its AR exchanges data; its outputs held when
// its frames stop (the data hold time ends the AR: Lost says so, until a controller connects again); the outputs last
// taken are the program's again after its cold start.
func TestTheControllerIsFollowed(t *testing.T) {
	network := vnet.New(1)
	defer network.Close()
	dn := newNode(t, network, 10, "192.168.0.10")
	defer dn.close()
	core := &fakeCore{}
	file := filepath.Join(t.TempDir(), "gsdml.xml")
	suite := dcp.IPSuite{Addr: netip.MustParseAddr("192.168.0.10"), Mask: netip.MustParseAddr("255.255.255.0"), Gateway: netip.MustParseAddr("0.0.0.0")}
	s := New(core, Port{Mux: dn.mux, Listen: dn.stack.ListenPacket, IP: suite, Close: func() {}}, file, "1.2.3", t.Logf)
	if err := s.SetConfig(testMap); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []ControllerState
	s.OnController(func(c ControllerState) { mu.Lock(); seen = append(seen, c); mu.Unlock() })
	last := func() ControllerState { mu.Lock(); defer mu.Unlock(); return seen[len(seen)-1] }
	if c := last(); c.Connected || c.Run || c.Lost != "" {
		t.Fatalf("before a controller: %+v", c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	raw, err := os.ReadFile(file)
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
	m, err := conf.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	connect := func(last byte, ip string) (*vnode, *controller.Controller, *controller.Device) {
		cn := newNode(t, network, last, ip)
		ctrl, err := controller.New(controller.Config{Mux: cn.mux, ListenPacket: cn.stack.ListenPacket, StationName: "plc-1"})
		if err != nil {
			t.Fatal(err)
		}
		d, err := ctrl.AddDevice(controller.DeviceConfig{StationName: "modbee-gw", Model: m, SendClockFactor: 32, ReductionRatio: 2})
		if err != nil {
			t.Fatal(err)
		}
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		defer wcancel()
		if err := d.WaitState(wctx, controller.StateRunning); err != nil {
			t.Fatalf("the controller did not connect: %v", err)
		}
		return cn, ctrl, d
	}
	cn, ctrl, d := connect(1, "192.168.0.1")
	eventually(t, "connected and running", func() bool { c := last(); return c.Connected && c.Run && c.Controllers == 1 && c.Lost == "" })
	_ = d.SetOutput(2, 2, []byte{0, 0, 0, 9}, pnio.IOxSGood)
	eventually(t, "setpoint 9", func() bool { return strings.Contains(strings.Join(core.got(), "; "), "setpoint=9") })
	if h := s.Held(); fmt.Sprint(h["setpoint"]) != "9" || len(h) != 2 {
		t.Fatalf("held %v", h)
	}

	// the controller's frames stop (its network gone): the data hold time ends the AR; the outputs stay as they were
	cn.close()
	eventually(t, "lost", func() bool { c := last(); return !c.Connected && !c.Run && strings.Contains(c.Lost, "plc-1") })
	if fmt.Sprint(s.Held()["setpoint"]) != "9" {
		t.Fatalf("held after the loss %v", s.Held())
	}
	_ = ctrl.Close()

	// a controller again: Lost goes
	_, ctrl2, _ := connect(2, "192.168.0.2")
	defer ctrl2.Close()
	eventually(t, "connected again", func() bool { c := last(); return c.Connected && c.Run && c.Lost == "" })
}
