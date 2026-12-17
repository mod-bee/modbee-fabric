// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An OpENer-shaped target on go-ethernetip's server: the identity, assemblies and configuration testdata/opener.eds
// describes, output echoed to input, and a reset handler that counts.
func startOpENerLike(t *testing.T) (*target, *atomic.Int32) {
	t.Helper()
	var resets atomic.Int32
	id := cip.Identity{VendorID: 1, DeviceType: 12, ProductCode: 65001, Revision: cip.Revision{Major: 2, Minor: 3}, SerialNumber: 123456789, ProductName: "OpENer PC"}
	srv, err := server.New(server.WithIdentity(id), server.WithIOAddress("127.0.0.1:0"),
		server.WithResetHandler(func(typ uint8) cip.GeneralStatus { resets.Add(int32(typ) + 1); return cip.StatusSuccess }))
	must(t, err)
	in, err := srv.AddAssembly(100, server.AssemblyInput, 32)
	must(t, err)
	out, err := srv.AddAssembly(150, server.AssemblyOutput, 32)
	must(t, err)
	_, err = srv.AddAssembly(151, server.AssemblyConfig, 10)
	must(t, err)
	for inst, kind := range map[uint32]server.AssemblyKind{152: server.AssemblyInputOnly, 153: server.AssemblyListenOnly} {
		_, err = srv.AddAssembly(inst, kind, 0)
		must(t, err)
	}
	out.OnWrite(func(data []byte, _ bool) { _ = in.SetData(data) })
	must(t, srv.Listen("127.0.0.1:0"))
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	return &target{srv: srv, host: "127.0.0.1", port: srv.Addr().(*net.TCPAddr).Port}, &resets
}

func openerEDS(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/opener.eds")
	must(t, err)
	return string(b)
}

func TestTheEDSCompletesAndChecksTheIOConnection(t *testing.T) {
	ioAddress = "127.0.0.1:0"
	tg, _ := startOpENerLike(t)
	text := openerEDS(t)
	// Nothing of the I/O connection typed but its kind: the EDS gives assemblies, sizes, RPI, configuration and key.
	c := tg.dial(t, map[string]any{"controller": "device", "eds": text, "io": "exclusive-owner"})
	if e := write(t, c, item(1, "O:0", pb.WireType_UINT16, 1), uint64(4321)); e != "" {
		t.Fatal(e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		vals, err := c.Read(context.Background(), []*pb.Item{item(2, "I:0", pb.WireType_UINT16, 1)})
		must(t, err)
		if x, _ := drv.FromValue(vals[0]); x == uint64(4321) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the echoed input: %v", vals[0])
		}
		time.Sleep(20 * time.Millisecond)
	}
	id, _ := c.Identity(context.Background())
	if !strings.Contains(id, "150 → 100") || !strings.Contains(id, "20ms") {
		t.Fatalf("identity %q", id)
	}
	// The configuration data the EDS's defaults make: 1500, Running, a pad, -5, a pad.
	got := read(t, c, item(3, "@4/151/3", pb.WireType_BYTES, 10), item(4, "@Param2", pb.WireType_UINT16, 1), item(5, "@Param3", pb.WireType_UINT16, 1))
	if show(got) != show([]any{[]byte{0xdc, 0x05, 1, 0, 0xfb, 0xff, 0xff, 0xff, 0, 0}, uint64(1), uint64(65001)}) {
		t.Fatalf("parameters: %s", show(got))
	}
	for cfg, why := range map[string]map[string]any{
		"octets":         {"inputSize": 31},
		"no assembly":    {"inputInstance": 101},
		"EDS's least":    {"rpiMs": 1},
		"the EDS is of":  {"electronicKey": "1/12/1/2.3"},
		"no Connection9": {"edsConnection": 9},
	} {
		js, _ := json.Marshal(mergeMaps(map[string]any{"host": tg.host, "port": tg.port, "controller": "device", "eds": text, "io": "exclusive-owner"}, why))
		if _, err := New().Dial(context.Background(), string(js)); err == nil || !strings.Contains(err.Error(), cfg) {
			t.Errorf("%v: %v (want %q)", why, err, cfg)
		}
	}
	js, _ := json.Marshal(map[string]any{"host": tg.host, "port": tg.port, "eds": "[Device]\nVendCode = 70000;"})
	if _, err := New().Dial(context.Background(), string(js)); err == nil || !strings.Contains(err.Error(), "EDS") {
		t.Errorf("a broken EDS: %v", err)
	}
}

func mergeMaps(a, b map[string]any) map[string]any {
	for k, v := range b {
		a[k] = v
	}
	return a
}

func TestEDSParametersArePoints(t *testing.T) {
	tg, _ := startOpENerLike(t)
	c := tg.dial(t, map[string]any{"controller": "device", "eds": openerEDS(t)})
	if e := write(t, c, item(1, "@Param8", pb.WireType_UINT16, 1), uint64(300)); e != "" {
		t.Fatal(e)
	}
	if got := read(t, c, item(2, "@Param8", pb.WireType_UINT16, 1)); show(got) != `[300]` {
		t.Fatalf("Param8: %s", show(got))
	}
	for v, why := range map[string]any{"above Param8's most": uint64(3601), "read only": uint64(2)} {
		a := "@Param8"
		if v == "read only" {
			a = "@Param2"
		}
		if e := write(t, c, item(4, a, pb.WireType_UINT16, 1), why); !strings.Contains(e, v) {
			t.Errorf("%s ← %v: %q (want %q)", a, why, e, v)
		}
	}
	// A parameter without a link path is the Parameter object's, which this device does not serve: bad, not down.
	vals, err := c.Read(context.Background(), []*pb.Item{item(5, "@Param6", pb.WireType_STRING, 1), item(6, "@Param99", pb.WireType_UINT8, 1)})
	if err != nil || vals[0].GetQuality() != drv.QualityBad || vals[1].GetQuality() != drv.QualityBad {
		t.Fatalf("Param6, Param99: %v %v", vals, err)
	}
	top := browse(t, c, "", 0)
	if top["eds:parameters"] == nil || top["@reset"] == nil {
		t.Fatalf("browse: %v", top)
	}
	params := browse(t, c, "eds:parameters", 0)
	if n := params["@Param6"]; n == nil || n.GetWireType() != pb.WireType_STRING || !strings.Contains(n.GetDescription(), "1 Running") {
		t.Fatalf("Param6: %v", n)
	}
	if n := params["@Param8"]; n == nil || n.GetWireType() != pb.WireType_UINT16 || !n.GetWritable() || !strings.Contains(n.GetDescription(), "s; 0 to 3600; default 120") {
		t.Fatalf("Param8: %v", n)
	}
	if n := params["@Param2"]; n.GetWritable() {
		t.Fatalf("Param2 is read only: %v", n)
	}
	if as := browse(t, c, "eds:assemblies", 0); as["@4/151/3"] == nil || as["@4/151/3"].GetCount() != 10 {
		t.Fatalf("assemblies: %v", as)
	}
	if cs := browse(t, c, "eds:connections", 0); !strings.Contains(cs["eds:connection/1"].GetDescription(), "output 150 (32 octets), input 100 (32 octets), RPI 20 ms") {
		t.Fatalf("connections: %v", cs)
	}
	// Without an EDS a parameter point is refused, saying why.
	plain := tg.dial(t, map[string]any{"controller": "device"})
	if e := write(t, plain, item(7, "@Param8", pb.WireType_UINT16, 1), uint64(1)); !strings.Contains(e, "no EDS") {
		t.Fatalf("no EDS: %q", e)
	}
}

func TestTheResetPointTakesOnlyAResetType(t *testing.T) {
	tg, resets := startOpENerLike(t)
	c := tg.dial(t, map[string]any{"controller": "device"})
	for _, v := range []any{true, int64(2), "reboot", 0.5} {
		if e := write(t, c, item(1, "@reset", pb.WireType_INT32, 1), v); !strings.Contains(e, "a reset is 0 or restart") {
			t.Fatalf("%v: %q", v, e)
		}
	}
	if resets.Load() != 0 {
		t.Fatal("a refused value reset the device")
	}
	if e := write(t, c, item(2, "@reset", pb.WireType_STRING, 1), "factory-defaults"); e != "" {
		t.Fatal(e)
	}
	if e := write(t, c, item(3, "@reset", pb.WireType_INT32, 1), int64(0)); e != "" {
		t.Fatal(e)
	}
	if resets.Load() != 2+1 {
		t.Fatalf("resets seen: %d (want type 1 then type 0)", resets.Load())
	}
	if got := read(t, c, item(4, "@reset", pb.WireType_STRING, 1)); show(got) != `["restart"]` {
		t.Fatalf("the last reset: %s", show(got))
	}
	if _, err := parse(item(5, "@reset", pb.WireType_BOOL, 1)); err == nil {
		t.Fatal("the reset point read as a bool")
	}
}
