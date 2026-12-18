// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"
	"github.com/otfabric/go-ethernetip/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The driver against go-ethernetip's own target: its Logix emulation (tags, templates, the tag list, Read-Modify-Write,
// the program name), its standard objects, its assemblies with Class 1 I/O, and ListIdentity over UDP.

var motor = ablogix.Template{
	ID: 0x123, Name: "Motor", Handle: 0xBEEF, Size: 4 + 16 + 4 + 88,
	Members: []ablogix.Member{
		{Name: "Speed", Type: ablogix.NewAtomicType(cip.TypeREAL, 0, 0), Offset: 0},
		{Name: "Count", Type: ablogix.NewAtomicType(cip.TypeDINT, 1, 0), Info: 4, Offset: 4},
		{Name: "ZZZZZZZZZZMotor0", Type: ablogix.NewAtomicType(cip.TypeSINT, 0, 0), Offset: 20},
		{Name: "Running", Type: ablogix.NewAtomicType(cip.TypeBOOL, 0, 0), Info: 0, Offset: 20},
		{Name: "Name", Type: ablogix.NewStructType(ablogix.StringTemplate.ID, 0), Offset: 24},
	},
}

// line nests an array of structures and an atomic array: Line.Motors[1].Count[2].
var line = ablogix.Template{
	ID: 0x124, Name: "Line", Handle: 0xCAFE, Size: 4 + 2*motor.Size + 12,
	Members: []ablogix.Member{
		{Name: "Id", Type: ablogix.NewAtomicType(cip.TypeDINT, 0, 0), Offset: 0},
		{Name: "Motors", Type: ablogix.NewStructType(motor.ID, 1), Info: 2, Offset: 4},
		{Name: "Speeds", Type: ablogix.NewAtomicType(cip.TypeREAL, 1, 0), Info: 3, Offset: 4 + 2*motor.Size},
	},
}

type target struct {
	srv  *server.Server
	ts   *ablogix.TagServer
	host string
	port int
}

func startTarget(t *testing.T, opts ...server.Option) *target {
	t.Helper()
	id := cip.Identity{VendorID: 1, DeviceType: 14, ProductCode: 166, Revision: cip.Revision{Major: 33, Minor: 11},
		SerialNumber: 0x00C0FFEE, ProductName: "1769-L33ER/A LOGIX5333ER"}
	srv, err := server.New(append([]server.Option{server.WithIdentity(id), server.WithIOAddress("127.0.0.1:0")}, opts...)...)
	must(t, err)
	in, err := srv.AddAssembly(100, server.AssemblyInput, 8)
	must(t, err)
	out, err := srv.AddAssembly(150, server.AssemblyOutput, 8)
	must(t, err)
	_, err = srv.AddAssembly(151, server.AssemblyConfig, 0)
	must(t, err)
	_, err = srv.AddAssembly(152, server.AssemblyInputOnly, 0)
	must(t, err)
	out.OnWrite(func(data []byte, _ bool) { _ = in.SetData(data) })
	ts := ablogix.NewTagServer(ablogix.WithProgramName("Line7"))
	must(t, ts.AddTemplate(motor))
	must(t, ts.AddTemplate(line))
	must(t, ts.AddTag("Counts", cip.TypeDINT, 100))
	must(t, ts.AddTag("Level", cip.TypeREAL))
	must(t, ts.AddTag("Flags", cip.TypeDINT))
	must(t, ts.AddTag("Bits", cip.TypeBOOL, 64))
	must(t, ts.AddTag("Grid", cip.TypeREAL, 3, 4))
	must(t, ts.AddTag("Total", cip.TypeULINT))
	must(t, ts.AddStructTag("Text", ablogix.StringTemplate.ID))
	must(t, ts.AddStructTag("Motor", motor.ID))
	must(t, ts.AddStructTag("Line", line.ID))
	must(t, ts.AddTag("Program:MainProgram.Speed", cip.TypeREAL))
	must(t, ts.AddTag("Local:1:I", cip.TypeDINT, 4))
	ts.Attach(srv)
	must(t, srv.Listen("127.0.0.1:0"))
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	a := srv.Addr().(*net.TCPAddr)
	return &target{srv: srv, ts: ts, host: "127.0.0.1", port: a.Port}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (tg *target) dial(t *testing.T, extra map[string]any) drv.Conn {
	t.Helper()
	cfg := map[string]any{"host": tg.host, "port": tg.port, "timeoutMs": 3000}
	for k, v := range extra {
		cfg[k] = v
	}
	js, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, string(js))
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func item(id uint32, a string, w pb.WireType, n uint32) *pb.Item {
	return &pb.Item{ItemId: id, Address: a, WireType: w, Count: n, BitIndex: -1}
}

func read(t *testing.T, c drv.Conn, its ...*pb.Item) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vals, err := c.Read(ctx, its)
	must(t, err)
	out := make([]any, len(vals))
	for i, v := range vals {
		if v.GetQuality() != drv.QualityGood {
			t.Fatalf("%s: quality %d", its[i].GetAddress(), v.GetQuality())
		}
		x, err := drv.FromValue(v)
		must(t, err)
		out[i] = x
	}
	return out
}

func write(t *testing.T, c drv.Conn, it *pb.Item, v any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := c.Write(ctx, []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0)}})
	must(t, err)
	return st[0].GetError()
}

func show(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestTagsAlongStructuresAndArrays(t *testing.T) {
	tg := startTarget(t)
	for _, extra := range []map[string]any{
		{},
		{"connectionSize": "large"},
		{"messaging": "unconnected"},
	} {
		c := tg.dial(t, extra)
		for _, w := range []struct {
			it *pb.Item
			v  any
		}{
			{item(1, "Counts[5]", pb.WireType_INT32, 1), int64(-123456)},
			{item(2, "Grid[2,3]", pb.WireType_FLOAT32, 1), 1.5},
			{item(3, "Line.Motors[1].Speed", pb.WireType_FLOAT32, 1), 2.25},
			{item(4, "Line.Motors[1].Count[2]", pb.WireType_INT32, 1), int64(42)},
			{item(5, "Program:MainProgram.Speed", pb.WireType_FLOAT32, 1), -7.5},
			{item(6, "Total", pb.WireType_UINT64, 1), uint64(1 << 63)},
			{item(7, "Text", pb.WireType_STRING, 1), "pump seven"},
			{item(8, "Counts[10]", pb.WireType_INT32, 3), []any{int64(1), int64(2), int64(3)}},
			{item(9, "Local:1:I[2]", pb.WireType_INT32, 1), int64(77)},
		} {
			if e := write(t, c, w.it, w.v); e != "" {
				t.Fatalf("%v: write %s: %s", extra, w.it.GetAddress(), e)
			}
			if got := read(t, c, w.it)[0]; show(got) != show(w.v) {
				t.Fatalf("%v: %s reads %s, wrote %s", extra, w.it.GetAddress(), show(got), show(w.v))
			}
		}
	}
	c := tg.dial(t, nil)
	if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "LOGIX5333ER (project Line7)") {
		t.Fatalf("identity %q, %v", id, err)
	}
}

func TestBitsChangeAloneWithReadModifyWrite(t *testing.T) {
	tg := startTarget(t)
	c := tg.dial(t, nil)
	if e := write(t, c, item(1, "Flags", pb.WireType_INT32, 1), int64(0x100)); e != "" {
		t.Fatal(e)
	}
	if e := write(t, c, item(2, "Flags.3", pb.WireType_BOOL, 1), true); e != "" {
		t.Fatal(e)
	}
	bit := &pb.Item{ItemId: 3, Address: "Flags", WireType: pb.WireType_BOOL, BitIndex: 8, Count: 1}
	if e := write(t, c, bit, false); e != "" {
		t.Fatal(e)
	}
	got := read(t, c, item(4, "Flags", pb.WireType_INT32, 1), item(5, "Flags.3", pb.WireType_BOOL, 1), bit, item(6, "Flags.3", pb.WireType_INT32, 1))
	if show(got) != `[8,true,false,1]` {
		t.Fatalf("Flags, Flags.3, bit 8, Flags.3 as a number: %s", show(got))
	}
	// A BOOL array: element 37 is bit 5 of its second DWORD.
	if e := write(t, c, item(7, "Bits[37]", pb.WireType_BOOL, 1), true); e != "" {
		t.Fatal(e)
	}
	v, err := tg.ts.Get("Bits")
	must(t, err)
	if w, _ := v.Uint(1); w != 1<<5 {
		t.Fatalf("Bits DWORD 1 = %#x", w)
	}
	got = read(t, c, item(8, "Bits[37]", pb.WireType_BOOL, 1), item(9, "Bits[36]", pb.WireType_BOOL, 1), item(10, "Bits[30]", pb.WireType_BOOL, 10))
	if show(got) != `[true,false,[false,false,false,false,false,false,false,true,false,false]]` {
		t.Fatalf("Bits: %s", show(got))
	}
	if e := write(t, c, item(11, "Level.3", pb.WireType_BOOL, 1), true); !strings.Contains(e, "not an integer") {
		t.Fatalf("a bit of a REAL: %q", e)
	}
}

func TestAStructureIsJSONOfItsMembers(t *testing.T) {
	tg := startTarget(t)
	c := tg.dial(t, nil)
	if e := write(t, c, item(1, "Motor", pb.WireType_JSON, 1), map[string]any{"Speed": 12.5, "Count": []any{1, 2, 3, 4}, "Running": true, "Name": "P-101"}); e != "" {
		t.Fatal(e)
	}
	got := read(t, c, item(2, "Motor", pb.WireType_JSON, 1), item(3, "Motor.Name", pb.WireType_STRING, 1), item(4, "Motor.Running", pb.WireType_BOOL, 1))
	if show(got) != `[{"Count":[1,2,3,4],"Name":"P-101","Running":true,"Speed":12.5},"P-101",true]` {
		t.Fatalf("Motor: %s", show(got))
	}
	// Writing some members keeps the others.
	if e := write(t, c, item(5, "Line", pb.WireType_JSON, 1), map[string]any{"Id": 7, "Motors": []any{map[string]any{"Name": "A"}, map[string]any{"Speed": 3}}}); e != "" {
		t.Fatal(e)
	}
	got = read(t, c, item(6, "Line", pb.WireType_JSON, 1))
	want := `[{"Id":7,"Motors":[{"Count":[0,0,0,0],"Name":"A","Running":false,"Speed":0},{"Count":[0,0,0,0],"Name":"","Running":false,"Speed":3}],"Speeds":[0,0,0]}]`
	if show(got) != want {
		t.Fatalf("Line: %s", show(got))
	}
	if got := read(t, c, item(7, "Line.Motors", pb.WireType_JSON, 1)); !strings.HasPrefix(show(got), `[[{"Count"`) {
		t.Fatalf("Line.Motors (the whole array): %s", show(got))
	}
	for v, why := range map[string]any{"no member": map[string]any{"Nope": 1}, "does not fit": map[string]any{"Count": []any{1, 2, 3, int64(1) << 40}}, "characters at most": map[string]any{"Name": strings.Repeat("x", 83)}} {
		if e := write(t, c, item(8, "Motor", pb.WireType_JSON, 1), why); !strings.Contains(e, v) {
			t.Fatalf("%v: %q (want %q)", why, e, v)
		}
	}
}

func browse(t *testing.T, c drv.Conn, from string, limit uint32) map[string]*pb.BrowseNode {
	t.Helper()
	out := map[string]*pb.BrowseNode{}
	err := c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{From: from, Limit: limit}, func(n *pb.BrowseNode) error {
		out[n.GetAddress()] = n
		return nil
	})
	must(t, err)
	return out
}

func TestBrowseWalksTheTagList(t *testing.T) {
	tg := startTarget(t)
	c := tg.dial(t, nil)
	top := browse(t, c, "", 0)
	for a, want := range map[string]string{
		"Counts": "INT32 100 DINT[100] leaf=false", "Bits": "BOOL 64 BOOL[64] leaf=false", "Grid": "FLOAT32 12 REAL[3,4] leaf=false",
		"Text": "STRING 1 ASCIISTRING82 leaf=true", "Motor": "JSON 1 Motor leaf=false", "Program:MainProgram": "WIRE_UNSPECIFIED 0 Program leaf=false",
		"Total": "UINT64 1 ULINT leaf=true", "Local:1:I": "INT32 4 DINT[4] leaf=false",
	} {
		n := top[a]
		if n == nil {
			t.Fatalf("no %s in %v", a, top)
		}
		if got := fmt.Sprintf("%s %d %s leaf=%v", n.GetWireType(), n.GetCount(), n.GetDescription(), !n.GetHasChildren()); got != want {
			t.Errorf("%s: %s (want %s)", a, got, want)
		}
	}
	if n := browse(t, c, "Program:MainProgram", 0)["Program:MainProgram.Speed"]; n == nil || n.GetWireType() != pb.WireType_FLOAT32 {
		t.Fatalf("program tags: %v", n)
	}
	members := browse(t, c, "Line.Motors[1]", 0)
	if len(members) != 4 || members["Line.Motors[1].Running"].GetWireType() != pb.WireType_BOOL || members["Line.Motors[1].Count"].GetCount() != 4 {
		t.Fatalf("members: %v", members)
	}
	grid := browse(t, c, "Grid", 0)
	if len(grid) != 12 || grid["Grid[2,3]"] == nil {
		t.Fatalf("Grid's elements: %v", grid)
	}
	if n := len(browse(t, c, "Counts", 5)); n != 5 {
		t.Fatalf("a limit of 5 gave %d", n)
	}
}

func TestAttributesOfAnyObject(t *testing.T) {
	tg := startTarget(t)
	for _, extra := range []map[string]any{{"controller": "device"}, {"controller": "device", "messaging": "unconnected"}} {
		c := tg.dial(t, extra)
		got := read(t, c, item(1, "@1/1/7", pb.WireType_STRING, 1), item(2, "@1/1/1", pb.WireType_UINT16, 1), item(3, "@0x01/0x01/0x06", pb.WireType_UINT32, 1),
			item(4, "@1/1/4", pb.WireType_UINT8, 2))
		if show(got) != `["1769-L33ER/A LOGIX5333ER",1,12648430,[33,11]]` {
			t.Fatalf("%v: identity attributes %s", extra, show(got))
		}
		if e := write(t, c, item(5, "@4/150/3", pb.WireType_UINT16, 4), []any{1, 2, 3, 65535}); e != "" {
			t.Fatal(e)
		}
		if got := read(t, c, item(6, "@4/100/3", pb.WireType_BYTES, 8)); show(got) != show([]any{[]byte{1, 0, 2, 0, 3, 0, 255, 255}}) {
			t.Fatalf("the input assembly after writing the output: %s", show(got))
		}
		ctx := context.Background()
		vals, err := c.Read(ctx, []*pb.Item{item(7, "@0x99/1/1", pb.WireType_UINT8, 1)})
		if err != nil || vals[0].GetQuality() != drv.QualityBad {
			t.Fatalf("no such object: %v %v", vals, err)
		}
		top := browse(t, c, "", 0)
		if top["@1/1/7"] == nil || top["Counts"] != nil {
			t.Fatalf("a device's browse: %v", top)
		}
	}
}

func TestIOConnection(t *testing.T) {
	ioAddress = "127.0.0.1:0"
	tg := startTarget(t)
	c := tg.dial(t, map[string]any{"controller": "device", "io": "exclusive-owner", "inputInstance": 100, "inputSize": 8, "outputInstance": 150,
		"outputSize": 8, "configInstance": 151, "rpiMs": 10})
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "I/O connection 150 → 100 (opened by the first I/O point)") {
		t.Fatalf("identity %q", id)
	}
	if e := write(t, c, item(1, "O:0", pb.WireType_INT32, 1), int64(-5)); e != "" {
		t.Fatal(e)
	}
	if e := write(t, c, item(2, "O:4.9", pb.WireType_BOOL, 1), true); e != "" {
		t.Fatal(e)
	}
	if e := write(t, c, item(3, "I:0", pb.WireType_INT32, 1), int64(1)); !strings.Contains(e, "read, not written") {
		t.Fatalf("writing the input: %q", e)
	}
	var mu sync.Mutex
	var seen []*pb.Value
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(4, "I:0", pb.WireType_INT32, 1), item(5, "I:5.1", pb.WireType_BOOL, 1),
		item(6, "Counts[1]", pb.WireType_INT32, 1)}, 100, func(v []*pb.Value) {
		mu.Lock()
		seen = append(seen, v...)
		mu.Unlock()
	})
	must(t, err)
	defer stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		vals, err := c.Read(context.Background(), []*pb.Item{item(7, "I:0", pb.WireType_INT32, 1), item(8, "I:5.1", pb.WireType_BOOL, 1),
			item(9, "O:run", pb.WireType_BOOL, 1), item(10, "O:0", pb.WireType_BYTES, 8)})
		must(t, err)
		got := make([]any, len(vals))
		for i, v := range vals {
			got[i], _ = drv.FromValue(v)
		}
		if show(got) == show([]any{int64(-5), true, true, []byte{0xfb, 0xff, 0xff, 0xff, 0, 2, 0, 0}}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the echoed input: %s", show(got))
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	ids := map[uint32]bool{}
	for _, v := range seen {
		if v.GetQuality() == drv.QualityGood {
			ids[v.GetItemId()] = true
		}
	}
	mu.Unlock()
	if !ids[4] || !ids[5] || !ids[6] {
		t.Fatalf("the subscription reported %v", ids)
	}
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "I/O connection 150 → 100 (connected") {
		t.Fatalf("identity %q", id)
	}
	// A second connection to the same outputs browses and tests without asking for them.
	other := tg.dial(t, map[string]any{"controller": "device", "io": "exclusive-owner", "inputInstance": 100, "inputSize": 8, "outputInstance": 150,
		"outputSize": 8, "rpiMs": 10})
	if n := browse(t, other, "", 0); n["O:0"] == nil || n["@1/1/7"] == nil {
		t.Fatalf("the second connection's browse: %v", n)
	}
	if e := write(t, other, item(13, "O:0", pb.WireType_INT32, 1), int64(1)); !strings.Contains(e, "I/O connection") {
		t.Fatalf("a second owner: %q", e)
	}
	if e := write(t, c, item(11, "O:run", pb.WireType_BOOL, 1), false); e != "" {
		t.Fatal(e)
	}
	if got := read(t, c, item(12, "O:run", pb.WireType_BOOL, 1)); show(got) != `[false]` {
		t.Fatalf("O:run: %s", show(got))
	}
}

// The I/O points are reported as the inputs arrive, at once (drv.Cyclic: the host gathers nothing), whatever the
// period: each new input within a few packet intervals (10 ms), not at the period (10 s), at which a tag is read.
func TestIOInputsAreReportedAsTheyArrive(t *testing.T) {
	ioAddress = "127.0.0.1:0"
	tg := startTarget(t)
	c := tg.dial(t, map[string]any{"controller": "device", "io": "exclusive-owner", "inputInstance": 100, "inputSize": 8, "outputInstance": 150,
		"outputSize": 8, "configInstance": 151, "rpiMs": 10})
	cy, ok := c.(drv.Cyclic)
	if !ok || !cy.Cyclic() {
		t.Fatal("an I/O connection is not drv.Cyclic: the host would gather its reports")
	}
	got := make(chan *pb.Value, 256)
	stop, err := cy.Subscribe(context.Background(), []*pb.Item{item(1, "I:0", pb.WireType_INT32, 1), item(2, "Counts[1]", pb.WireType_INT32, 1)}, 10000,
		func(vals []*pb.Value) {
			for _, v := range vals {
				got <- v
			}
		})
	must(t, err)
	defer stop()
	tags := 0
	for k := int64(1); k <= 5; k++ {
		// the target echoes its output assembly into its input assembly
		if e := write(t, c, item(3, "O:0", pb.WireType_INT32, 1), k); e != "" {
			t.Fatal(e)
		}
		set := time.Now()
		for done := false; !done; {
			select {
			case v := <-got:
				if v.GetItemId() == 2 {
					tags++
				} else if x, _ := drv.FromValue(v); x == k {
					done = true
				}
			case <-time.After(time.Second):
				t.Fatalf("input %d not reported within 1 s (the period is 10 s)", k)
			}
		}
		if took := time.Since(set); took > 500*time.Millisecond {
			t.Fatalf("input %d reported %v after the output was written", k, took)
		}
	}
	if tags != 1 {
		t.Fatalf("the tag was reported %d times, want once (its period is 10 s)", tags)
	}
}

func TestDiscoverFindsTheController(t *testing.T) {
	tg := startTarget(t)
	var found []*pb.DiscoveredDevice
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cfg := fmt.Sprintf(`{"address":"127.0.0.1","port":%d}`, tg.srv.UDPAddr().(*net.UDPAddr).Port)
	err := New().Discover(ctx, &pb.DiscoverRequest{ConfigJson: cfg}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	})
	must(t, err)
	want := fmt.Sprintf(`{"controller":"logix","host":"127.0.0.1","path":"1,0","port":%d}`, tg.port)
	if len(found) != 1 || found[0].GetConfigJson() != want || found[0].GetName() != "1769-L33ER/A LOGIX5333ER" {
		t.Fatalf("found %v (want %s)", found, want)
	}
}

func TestTLS(t *testing.T) {
	caPEM, serverCert := certificates(t)
	tg := startTarget(t, server.WithTLS(&tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12}))
	c := tg.dial(t, map[string]any{"tls": true, "caPem": caPEM, "serverName": "plc.test"})
	if got := read(t, c, item(1, "Level", pb.WireType_FLOAT32, 1)); show(got) != `[0]` {
		t.Fatalf("over TLS: %s", show(got))
	}
	js, _ := json.Marshal(map[string]any{"host": tg.host, "port": tg.port, "tls": true, "serverName": "plc.test", "timeoutMs": 2000})
	if _, err := New().Dial(context.Background(), string(js)); err == nil {
		t.Fatal("a certificate no CA signed was taken")
	}
}

// certificates is a CA (PEM) and a server certificate it signed for plc.test.
func certificates(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "rig CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	must(t, err)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "plc.test"}, DNSNames: []string{"plc.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	must(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// A target that falls silent: the I/O points are not connected from the connection's timeout on (OnState), not from
// the subscription's next period (10 s).
func TestATimedOutIOConnectionIsReportedAtOnce(t *testing.T) {
	ioAddress = "127.0.0.1:0"
	tg := startTarget(t)
	c := tg.dial(t, map[string]any{"controller": "device", "io": "exclusive-owner", "inputInstance": 100, "inputSize": 8, "outputInstance": 150,
		"outputSize": 8, "configInstance": 151, "rpiMs": 10})
	got := make(chan *pb.Value, 256)
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "I:0", pb.WireType_INT32, 1)}, 10000,
		func(vals []*pb.Value) {
			for _, v := range vals {
				got <- v
			}
		})
	must(t, err)
	defer stop()
	for good := false; !good; {
		select {
		case v := <-got:
			good = v.GetQuality() == drv.QualityGood
		case <-time.After(5 * time.Second):
			t.Fatal("no good input")
		}
	}
	_ = tg.srv.Close()
	silent := time.Now()
	for {
		select {
		case v := <-got:
			if v.GetQuality() == drv.QualityNotConnected {
				if took := time.Since(silent); took > 2*time.Second {
					t.Fatalf("not connected %v after the target fell silent", took)
				}
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the timed-out connection not reported within 5 s (the period is 10 s)")
		}
	}
}
