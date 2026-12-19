// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/client"
	ablogix "github.com/otfabric/go-ethernetip/logix"
	"github.com/otfabric/go-ethernetip/scanner"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is core's write path: every write recorded, a status per tag to refuse with.
type fakeCore struct {
	mu       sync.Mutex
	writes   []write
	refuse   map[string]cip.GeneralStatus
	failNext int   // writes that fail before they succeed again (a device that does not answer)
	failWith error // how they fail (nil: the device did not answer)
}

type write struct {
	tag    string
	value  any
	client string
}

func (f *fakeCore) Write(_ context.Context, tag string, v any, client string) (*northbound.Value, cip.GeneralStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, write{tag, v, client})
	if st, ok := f.refuse[tag]; ok {
		return nil, st, errors.New("refused")
	}
	if f.failNext > 0 {
		f.failNext--
		if f.failWith != nil {
			return nil, StatusDeviceState, f.failWith
		}
		return nil, StatusDeviceState, errors.New("the device did not answer")
	}
	return &northbound.Value{ID: tag, V: v, Q: 192}, StatusOK, nil
}

func (f *fakeCore) taken() []write {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

func testConfig() Config {
	return Config{
		Version: 1, RunIdleOutputs: true,
		Identity: Identity{VendorID: 0xFFFF, DeviceType: 12, ProductCode: 7, Major: 2, Minor: 3, SerialNumber: 0x1234, ProductName: "ModBee test"},
		Assemblies: []Assembly{
			{Instance: 100, Kind: "input", Size: 16, Points: []IOPoint{
				{TagID: "speed", Offset: 0, Bit: -1, WireType: "float32", Path: "pump/speed"},
				{TagID: "count", Offset: 4, Bit: -1, WireType: "int32", Path: "pump/count"},
				{TagID: "run", Offset: 8, Bit: 2, WireType: "bool", Path: "pump/run"},
			}},
			{Instance: 150, Kind: "output", Size: 8, Points: []IOPoint{
				{TagID: "setpoint", Offset: 0, Bit: -1, WireType: "int16", Writable: true, Path: "pump/setpoint"},
				{TagID: "locked", Offset: 2, Bit: -1, WireType: "int16", Writable: false, Path: "pump/locked"},
				{TagID: "start", Offset: 4, Bit: 0, WireType: "bool", Writable: true, Path: "pump/start"},
			}},
			{Instance: 151, Kind: "config", Size: 4, Points: []IOPoint{
				{TagID: "limit", Offset: 0, Bit: -1, WireType: "uint32", Writable: true, Path: "pump/limit"},
			}},
			{Instance: 198, Kind: "input-only"},
			{Instance: 199, Kind: "listen-only"},
		},
		Tags: []TagPoint{
			{TagID: "speed", Name: "Pump_Speed", WireType: "float32", Path: "pump/speed"},
			{TagID: "setpoint", Name: "Pump_Setpoint", WireType: "int32", Writable: true, Path: "pump/setpoint"},
			{TagID: "name", Name: "Program:Main.Name", WireType: "string", Writable: true, Path: "pump/name"},
			{TagID: "run", Name: "Running", WireType: "bool", Path: "pump/run"},
		},
	}
}

func live() []northbound.Value {
	return []northbound.Value{
		{ID: "speed", V: 12.5, Q: 192}, {ID: "count", V: float64(-7), Q: 192}, {ID: "run", V: true, Q: 192},
		{ID: "setpoint", V: float64(40), Q: 192}, {ID: "name", V: "P-7", Q: 192},
	}
}

func start(t *testing.T, cfg Config, core *fakeCore, pki string) (*Server, string) {
	t.Helper()
	s := New(core, pki, t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); s.Stop() })
	if err := s.Start(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	s.SetValues(live())
	_, port, _ := net.SplitHostPort(s.Addr().String())
	return s, "127.0.0.1:" + port
}

func dial(t *testing.T, addr string, opts ...client.Option) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, addr, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func wantStatus(t *testing.T, err error, st cip.GeneralStatus) {
	t.Helper()
	var ce *ethernetip.CIPError
	if !errors.As(err, &ce) || ce.Status != st {
		t.Fatalf("got %v, want status 0x%02X", err, uint8(st))
	}
}

func TestIdentityAndDiscovery(t *testing.T) {
	_, addr := start(t, testConfig(), &fakeCore{}, "")
	c := dial(t, addr)
	id, err := c.Identity(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if id.ProductName != "ModBee test" || id.ProductCode != 7 || id.SerialNumber != 0x1234 || id.Revision.Major != 2 || id.Revision.Minor != 3 {
		t.Fatalf("identity %+v", id)
	}
	if id.Status&cip.StatusConfigured == 0 || id.Status&cip.StatusMinorRecoverableFault != 0 {
		t.Fatalf("status %v with every value good", id.Status)
	}
	li, err := c.ListIdentity(ctx5(t))
	if err != nil || li.ProductName != "ModBee test" {
		t.Fatalf("ListIdentity %+v %v", li, err)
	}
	// A client may not reset it.
	wantStatus(t, c.Reset(ctx5(t), cip.ClassIdentity, 1, 0), StatusPrivilege)
	// Over UDP too, on the same port.
	dev, err := client.ListIdentity(ctx5(t), addr)
	if err != nil || dev.Identity.ProductName != "ModBee test" {
		t.Fatalf("ListIdentity over UDP %+v %v", dev, err)
	}
}

func TestExplicitAssemblies(t *testing.T) {
	core := &fakeCore{}
	s, addr := start(t, testConfig(), core, "")
	c := dial(t, addr)
	in, err := c.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3)
	if err != nil || len(in) != 16 {
		t.Fatalf("input %x %v", in, err)
	}
	if f := math.Float32frombits(binary.LittleEndian.Uint32(in)); f != 12.5 {
		t.Fatalf("speed %v", f)
	}
	if n := int32(binary.LittleEndian.Uint32(in[4:])); n != -7 {
		t.Fatalf("count %d", n)
	}
	if in[8] != 1<<2 {
		t.Fatalf("run bit %08b", in[8])
	}
	// A live change is in the next read; a value that is not good keeps the last good one and flags the identity.
	s.SetValues([]northbound.Value{{ID: "count", V: float64(9), Q: 192}, {ID: "speed", V: 99.0, Q: 0}})
	in, _ = c.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3)
	if n := int32(binary.LittleEndian.Uint32(in[4:])); n != 9 || math.Float32frombits(binary.LittleEndian.Uint32(in)) != 12.5 {
		t.Fatalf("after the change %x", in)
	}
	if id, _ := c.Identity(ctx5(t)); id.Status&cip.StatusMinorRecoverableFault == 0 {
		t.Fatalf("status %v with a bad value", id.Status)
	}

	// Set_Attribute_Single on the output: each changed point to core, a read-only one refused (never to core).
	out := make([]byte, 8)
	binary.LittleEndian.PutUint16(out, 321)
	binary.LittleEndian.PutUint16(out[2:], 5)
	out[4] = 1
	if err := c.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 150, 3, out); err != nil {
		t.Fatal(err)
	}
	got := waitWrites(t, core, 2)
	if got[0].tag != "setpoint" || got[0].value != int64(321) || got[0].client != "assembly 150" || got[1].tag != "start" || got[1].value != true {
		t.Fatalf("writes %+v", got)
	}
	// The same data again writes nothing; one change writes that point only.
	_ = c.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 150, 3, out)
	out[4] = 0
	_ = c.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 150, 3, out)
	if got := waitWrites(t, core, 1); got[0].tag != "start" || got[0].value != false {
		t.Fatalf("writes %+v", got)
	}
	if st := s.Status(); st.Exceptions == 0 || st.LastError == nil || !strings.Contains(st.LastError.Message, "read only") {
		t.Fatalf("status %+v", st)
	}
	// The input assembly is the gateway's: not written by a client.
	if err := c.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3, make([]byte, 16)); err == nil {
		t.Fatal("the input assembly took a write")
	}
}

func waitWrites(t *testing.T, core *fakeCore, n int) []write {
	t.Helper()
	var got []write
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		got = append(got, core.taken()...)
		if len(got) >= n {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	got = append(got, core.taken()...)
	if len(got) != n {
		t.Fatalf("%d writes, want %d: %+v", len(got), n, got)
	}
	return got
}

func TestClassOneIO(t *testing.T) {
	core := &fakeCore{}
	s, addr := start(t, testConfig(), core, "")
	c := dial(t, addr)
	sc, err := scanner.New(c, scanner.WithLocalAddr("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close(context.Background()) })
	out := make([]byte, 8)
	binary.LittleEndian.PutUint16(out, 77)
	cfgData := binary.LittleEndian.AppendUint32(nil, 5000)
	io, err := sc.Open(ctx5(t), scanner.IOConfig{ConfigInstance: 151, ConfigData: cfgData, OutputInstance: 150, InputInstance: 100,
		OutputSize: 8, InputSize: 16, RPI: 10 * time.Millisecond, Output: out})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = io.Close(context.Background()) }()
	var in []byte
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if in, _, _ = io.Input(); len(in) == 16 && in[8] != 0 {
			break
		}
	}
	if len(in) != 16 || math.Float32frombits(binary.LittleEndian.Uint32(in)) != 12.5 || in[8] != 1<<2 {
		t.Fatalf("input %x", in)
	}
	// The status counts the connection's datagrams (the scanner's first may come after the adapter's first reached it).
	cs := s.Status().Connections
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cs = s.Status().Connections; len(cs) == 1 && cs[0].Received > 0 {
			break
		}
	}
	if len(cs) != 1 || !cs[0].IO || cs[0].Sent == 0 || cs[0].Received == 0 {
		t.Fatalf("connections %+v", cs)
	}
	got := waitWrites(t, core, 3)
	want := map[string]any{"limit": uint64(5000), "setpoint": int64(77), "start": false}
	for _, w := range got {
		if want[w.tag] != w.value {
			t.Fatalf("writes %+v", got)
		}
	}
	// Idle outputs (the scanner in program mode) are not written.
	io.SetRun(false)
	binary.LittleEndian.PutUint16(out, 78)
	_ = io.SetOutput(out)
	time.Sleep(200 * time.Millisecond)
	if w := core.taken(); len(w) != 0 {
		t.Fatalf("idle outputs written: %+v", w)
	}
	io.SetRun(true)
	if got := waitWrites(t, core, 1); got[0].value != int64(78) {
		t.Fatalf("writes %+v", got)
	}
	// A write core does not take (its device does not answer) is tried again while the scanner sends the same output,
	// until core takes it; then nothing more.
	core.mu.Lock()
	core.failNext = 2
	core.mu.Unlock()
	binary.LittleEndian.PutUint16(out, 79)
	_ = io.SetOutput(out)
	var tries []write
	for end := time.Now().Add(5 * time.Second); len(tries) < 3 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		tries = append(tries, core.taken()...)
	}
	time.Sleep(1500 * time.Millisecond)
	tries = append(tries, core.taken()...)
	if len(tries) != 3 || tries[0].value != int64(79) || tries[2].value != int64(79) {
		t.Fatalf("setpoint 79: %+v, want three tries (two failed, one taken)", tries)
	}
	// A write core refuses (a 4xx: the tag is read only) is tried once and counted once while the scanner sends the
	// same output.
	before := s.Status().Exceptions
	core.mu.Lock()
	core.failNext, core.failWith = 1, &northbound.Error{Status: 400, Message: "This tag is read-only."}
	core.mu.Unlock()
	binary.LittleEndian.PutUint16(out, 80)
	_ = io.SetOutput(out)
	tries = waitWrites(t, core, 1)
	time.Sleep(1500 * time.Millisecond)
	tries = append(tries, core.taken()...)
	if e := s.Status().Exceptions - before; len(tries) != 1 || tries[0].value != int64(80) || e != 1 {
		t.Fatalf("setpoint 80 refused: %+v, %d exceptions; want one try, one exception", tries, e)
	}
	// So is one core answers with another status than StatusDeviceState (a privilege violation: core refused the
	// value).
	before = s.Status().Exceptions
	core.mu.Lock()
	core.refuse = map[string]cip.GeneralStatus{"setpoint": StatusPrivilege}
	core.mu.Unlock()
	binary.LittleEndian.PutUint16(out, 82)
	_ = io.SetOutput(out)
	tries = waitWrites(t, core, 1)
	time.Sleep(1500 * time.Millisecond)
	tries = append(tries, core.taken()...)
	if e := s.Status().Exceptions - before; len(tries) != 1 || tries[0].value != int64(82) || e != 1 {
		t.Fatalf("setpoint 82 refused: %+v, %d exceptions; want one try, one exception", tries, e)
	}
	core.mu.Lock()
	core.refuse = nil
	core.mu.Unlock()
	// One core could not take then (a 503) is tried again, as one that did not reach it.
	core.mu.Lock()
	core.failNext, core.failWith = 1, &northbound.Error{Status: 503, Message: "busy"}
	core.mu.Unlock()
	binary.LittleEndian.PutUint16(out, 81)
	_ = io.SetOutput(out)
	tries = nil
	for end := time.Now().Add(5 * time.Second); len(tries) < 2 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		tries = append(tries, core.taken()...)
	}
	time.Sleep(1500 * time.Millisecond)
	tries = append(tries, core.taken()...)
	if len(tries) != 2 || tries[0].value != int64(81) || tries[1].value != int64(81) {
		t.Fatalf("setpoint 81: %+v, want two tries (one failed, one taken)", tries)
	}
}

// multicastInterface is an up interface with multicast and an IPv4 address, or skips.
func multicastInterface(t *testing.T) (*net.Interface, string) {
	t.Helper()
	ifs, _ := net.Interfaces()
	for i := range ifs {
		f := ifs[i]
		if f.Flags&net.FlagUp == 0 || f.Flags&net.FlagMulticast == 0 || f.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := f.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				return &ifs[i], n.IP.String()
			}
		}
	}
	t.Skip("no interface with multicast here")
	return nil, ""
}

func TestClassOneMulticastAndHeartbeats(t *testing.T) {
	ifi, ip := multicastInterface(t)
	cfg := testConfig()
	cfg.MulticastInterface = ifi.Name
	_, addr := start(t, cfg, &fakeCore{}, "")
	// Reached on that interface's address; the scanner bound to no one address (a socket bound to one receives no
	// multicast).
	_, port, _ := net.SplitHostPort(addr)
	c := dial(t, ip+":"+port)
	sc, err := scanner.New(c, scanner.WithLocalAddr("0.0.0.0:0"), scanner.WithMulticastInterface(ifi))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close(context.Background()) })
	// Input only: the heartbeat as the O->T point, the input produced multicast.
	io, err := sc.Open(ctx5(t), scanner.IOConfig{OutputInstance: 198, InputInstance: 100, InputSize: 16, RPI: 20 * time.Millisecond, Multicast: true, MulticastInterface: ifi})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = io.Close(context.Background()) }()
	if !io.Info().Group.IsValid() {
		t.Fatalf("not multicast: %+v", io.Info())
	}
	var in []byte
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if in, _, _ = io.Input(); len(in) == 16 {
			break
		}
	}
	if len(in) != 16 || int32(binary.LittleEndian.Uint32(in[4:])) != -7 {
		t.Fatalf("multicast input %x", in)
	}
}

func TestLogixTags(t *testing.T) {
	core := &fakeCore{refuse: map[string]cip.GeneralStatus{}}
	s, addr := start(t, testConfig(), core, "")
	route, _ := cip.ParseRoute("1/0")
	lc := ablogix.NewClient(dial(t, addr, client.WithRoute(route)))
	v, err := lc.Read(ctx5(t), "Pump_Speed", 1)
	if f, _ := v.Float(0); err != nil || f != 12.5 {
		t.Fatalf("Pump_Speed %v %v", v, err)
	}
	if v, err := lc.Read(ctx5(t), "Program:Main.Name", 1); err != nil {
		t.Fatal(err)
	} else if txt, _ := v.Text(0); txt != "P-7" {
		t.Fatalf("name %q", txt)
	}
	if v, _ := lc.Read(ctx5(t), "Running", 1); v.Type != cip.TypeBOOL {
		t.Fatalf("Running %v", v)
	}
	tags, err := lc.ListTags(ctx5(t), "")
	if err != nil || len(tags) < 3 {
		t.Fatalf("tag list %v %v", tags, err)
	}

	// Not good: refused with 0x10 until it is good again.
	s.SetValues([]northbound.Value{{ID: "speed", V: 1.0, Q: 0}})
	_, err = lc.Read(ctx5(t), "Pump_Speed", 1)
	wantStatus(t, err, StatusDeviceState)
	s.SetValues([]northbound.Value{{ID: "speed", V: 3.0, Q: 192}})
	if v, err := lc.Read(ctx5(t), "Pump_Speed", 1); err != nil {
		t.Fatal(err)
	} else if f, _ := v.Float(0); f != 3 {
		t.Fatalf("Pump_Speed %v", f)
	}
	s.SetStale()
	_, err = lc.Read(ctx5(t), "Pump_Speed", 1)
	wantStatus(t, err, StatusDeviceState)
	s.SetValues(nil)

	// A write goes to core first, named by the client's address.
	dv, _ := ablogix.Ints(cip.TypeDINT, 55)
	if err := lc.Write(ctx5(t), "Pump_Setpoint", dv); err != nil {
		t.Fatal(err)
	}
	if got := core.taken(); len(got) != 1 || got[0].tag != "setpoint" || got[0].value != int64(55) || got[0].client != "127.0.0.1" {
		t.Fatalf("writes %+v", got)
	}
	sv, _ := ablogix.Strings("P-8")
	if err := lc.Write(ctx5(t), "Program:Main.Name", sv); err != nil {
		t.Fatal(err)
	}
	if got := core.taken(); len(got) != 1 || got[0].value != "P-8" {
		t.Fatalf("writes %+v", got)
	}
	// Read only: refused, never to core.
	fv, _ := ablogix.Floats(cip.TypeREAL, 1)
	wantStatus(t, lc.Write(ctx5(t), "Pump_Speed", fv), StatusPrivilege)
	if got := core.taken(); len(got) != 0 {
		t.Fatalf("a read-only write reached core: %+v", got)
	}
	// Refused by core: its status, and the tag keeps its value.
	core.mu.Lock()
	core.refuse["setpoint"] = StatusDeviceState
	core.mu.Unlock()
	dv, _ = ablogix.Ints(cip.TypeDINT, 66)
	wantStatus(t, lc.Write(ctx5(t), "Pump_Setpoint", dv), StatusDeviceState)
	if v, _ := lc.Read(ctx5(t), "Pump_Setpoint", 1); v.Data[0] == 66 {
		t.Fatal("the refused value was taken")
	}
	// A name that is not served.
	_, err = lc.Read(ctx5(t), "Nope", 1)
	wantStatus(t, err, cip.StatusPathDestinationUnknown)
}

func TestConfigChangeAndAllowList(t *testing.T) {
	s, addr := start(t, testConfig(), &fakeCore{}, "")
	c := dial(t, addr)
	// A point moved to another tag: taken without a restart (the session stays).
	cfg := testConfig()
	cfg.Version = 2
	cfg.Assemblies[0].Points[1].TagID = "setpoint"
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	in, err := c.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3)
	if err != nil || int32(binary.LittleEndian.Uint32(in[4:])) != 40 {
		t.Fatalf("after the change %x %v", in, err)
	}
	// A new assembly makes the server again.
	cfg.Version = 3
	cfg.Assemblies = append(cfg.Assemblies, Assembly{Instance: 101, Kind: "input", Size: 4, Points: []IOPoint{{TagID: "count", Bit: -1, WireType: "int32", Path: "pump/count"}}})
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(s.Addr().String())
	c2 := dial(t, "127.0.0.1:"+port)
	if in, err := c2.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 101, 3); err != nil || int32(binary.LittleEndian.Uint32(in)) != -7 {
		t.Fatalf("new assembly %x %v", in, err)
	}
	// Clients outside the allowlist are refused.
	cfg.Version = 4
	cfg.Allow = []string{"10.9.9.0/24"}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c3, err := client.Dial(ctx, "127.0.0.1:"+port); err == nil {
		_, err = c3.Identity(ctx)
		_ = c3.Close()
		if err == nil {
			t.Fatal("a client outside the allowlist was served")
		}
	}
	// Nor does a ListIdentity over UDP get an answer.
	uctx, ucancel := context.WithTimeout(context.Background(), time.Second)
	defer ucancel()
	if dev, err := client.ListIdentity(uctx, "127.0.0.1:"+port); err == nil {
		t.Fatalf("a client outside the allowlist was answered over UDP: %+v", dev)
	}
	if st := s.Status(); st.Refused == 0 {
		t.Fatalf("status %+v", st)
	}
}

// TestAssemblyWithoutWritablePoints: a Set_Attribute_Single to an assembly no point of which a client may write is
// refused before the assembly takes it.
func TestAssemblyWithoutWritablePoints(t *testing.T) {
	cfg := testConfig()
	for i := range cfg.Assemblies {
		if cfg.Assemblies[i].Instance == 150 {
			for j := range cfg.Assemblies[i].Points {
				cfg.Assemblies[i].Points[j].Writable = false
			}
		}
	}
	core := &fakeCore{}
	s, addr := start(t, cfg, core, "")
	c := dial(t, addr)
	if err := c.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 150, 3, make([]byte, 8)); err == nil {
		t.Fatal("an assembly with no writable point was written")
	}
	time.Sleep(100 * time.Millisecond)
	if w := core.taken(); len(w) != 0 {
		t.Fatalf("writes %+v", w)
	}
	if s.Status().Refused == 0 {
		t.Fatal("the refusal was not counted")
	}
}

func TestCompileRefuses(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"overlap":       func(c *Config) { c.Assemblies[0].Points[1].Offset = 2 },
		"past the end":  func(c *Config) { c.Assemblies[0].Points[1].Offset = 14 },
		"bit not bool":  func(c *Config) { c.Assemblies[0].Points[1].Bit = 3 },
		"string in I/O": func(c *Config) { c.Assemblies[0].Points[1].WireType = "string" },
		"twice":         func(c *Config) { c.Assemblies[1].Instance = 100 },
		"heartbeat":     func(c *Config) { c.Assemblies[3].Size = 4 },
		"input written": func(c *Config) { c.Assemblies[0].Points[0].Writable = true },
		"tag name":      func(c *Config) { c.Tags[0].Name = "1abc" },
		"same name":     func(c *Config) { c.Tags[1].Name = "pump_speed" },
		"kind":          func(c *Config) { c.Assemblies[0].Kind = "other" },
	} {
		c := testConfig()
		edit(&c)
		if _, err := compile(c); err == nil {
			t.Errorf("%s: compiled", name)
		}
	}
	// Bits of one octet do not overlap.
	c := testConfig()
	c.Assemblies[0].Points = append(c.Assemblies[0].Points, IOPoint{TagID: "x", Offset: 8, Bit: 3, WireType: "bool"})
	if _, err := compile(c); err != nil {
		t.Fatal(err)
	}
}

func TestTLSTrustOnApproval(t *testing.T) {
	pki := t.TempDir()
	cfg := testConfig()
	cfg.Security, cfg.ClientCerts = "tls", true
	_, addr := start(t, cfg, &fakeCore{}, pki)
	cert := clientCert(t)
	tc := &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{cert}} //nolint:gosec // the test's self-signed server
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr, client.WithTLS(tc)); err == nil {
		_, err = c.Identity(ctx)
		_ = c.Close()
		if err == nil {
			t.Fatal("an untrusted client was served")
		}
	}
	rejected, _ := filepath.Glob(filepath.Join(pki, "rejected", "*.pem"))
	if len(rejected) != 1 || !strings.Contains(rejected[0], "test client") {
		t.Fatalf("rejected %v", rejected)
	}
	// An administrator trusts it (core moves the file): the next session is served.
	if err := os.MkdirAll(filepath.Join(pki, "trusted", "certs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rejected[0], filepath.Join(pki, "trusted", "certs", filepath.Base(rejected[0]))); err != nil {
		t.Fatal(err)
	}
	c := dial(t, addr, client.WithTLS(tc))
	if id, err := c.Identity(ctx5(t)); err != nil || id.ProductName != "ModBee test" {
		t.Fatalf("trusted %+v %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(pki, "own", "cert.pem")); err != nil {
		t.Fatal(err)
	}
}

func clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestLimitsPerClientAndPacket: the CIP connections one client address may hold, and the largest packet a session may
// send (a larger one closes it).
func TestLimitsPerClientAndPacket(t *testing.T) {
	cfg := testConfig()
	cfg.MaxConnectionsPerClient, cfg.MaxPacket, cfg.DiscoveryDelayMs, cfg.CloseTimeoutSeconds = 1, 1024, 500, 2
	s, addr := start(t, cfg, &fakeCore{}, "")
	a := dial(t, addr)
	first, err := a.OpenConnection(ctx5(t), client.ConnectionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close(context.Background()) }()
	b := dial(t, addr)
	if second, err := b.OpenConnection(ctx5(t), client.ConnectionOptions{}); err == nil {
		_ = second.Close(context.Background())
		t.Fatal("a second connection of the same client address was opened past its limit")
	}
	// 1100 octets of data are a packet past 1024: the session ends, and a later request finds it gone.
	if err := b.SetAttributeSingle(ctx5(t), cip.ClassAssembly, 150, 3, make([]byte, 1100)); err == nil {
		t.Fatal("a packet past the largest was taken")
	}
	if _, err := b.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3); err == nil {
		t.Fatal("the session that sent a packet past the largest is still served")
	}
	if in, err := a.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3); err != nil || len(in) != 16 {
		t.Fatalf("another session: %x %v", in, err)
	}
	// Each refusal is a security event: logged, and counted as refused on the card.
	if r := s.Status().Refused; r < 2 {
		t.Fatalf("refused %d, want the connection past the limit and the packet past the largest", r)
	}
}

// The card's commands: a CIP connection closed by its id as a Forward_Close would, a client's TCP connection ended
// by its id, and a command for what is gone answered "not found".
func TestCommandsEndConnections(t *testing.T) {
	s, addr := start(t, testConfig(), &fakeCore{}, "")
	c := dial(t, addr)
	sc, err := scanner.New(c, scanner.WithLocalAddr("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close(context.Background()) })
	io, err := sc.Open(ctx5(t), scanner.IOConfig{OutputInstance: 150, InputInstance: 100, OutputSize: 8, InputSize: 16,
		RPI: 10 * time.Millisecond, Output: make([]byte, 8)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = io.Close(context.Background()) }()
	st := s.Status()
	if len(st.Connections) != 1 || st.Connections[0].ID == 0 || len(st.Clients) != 1 || st.Clients[0].ID == "" {
		t.Fatalf("status %+v", st)
	}
	cmd := func(kind string, id any) (any, error) {
		args, _ := json.Marshal(map[string]any{"id": id})
		return s.Command(context.Background(), northbound.Command{ID: "1", Kind: kind, Args: args})
	}
	if _, err := cmd("close-connection", st.Connections[0].ID); err != nil {
		t.Fatal(err)
	}
	if cs := s.Status().Connections; len(cs) != 0 {
		t.Fatalf("still open: %+v", cs)
	}
	if _, err := cmd("close-connection", st.Connections[0].ID); !errors.Is(err, northbound.ErrNotFound) {
		t.Fatalf("closed twice: %v", err)
	}
	if _, err := cmd("disconnect", st.Clients[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetAttributeSingle(ctx5(t), cip.ClassAssembly, 100, 3); err == nil {
		t.Fatal("the ended client still reads")
	}
	for end := time.Now().Add(3 * time.Second); len(s.Status().Clients) != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("clients %+v", s.Status().Clients)
		}
	}
	if _, err := cmd("disconnect", st.Clients[0].ID); !errors.Is(err, northbound.ErrNotFound) {
		t.Fatalf("ended twice: %v", err)
	}
	if _, err := cmd("reboot", 1); !errors.Is(err, northbound.ErrUnknownCommand) {
		t.Fatalf("unknown command: %v", err)
	}
}

// Attributes of CIP objects of the person's own classes: read as their tags' last good values (singly, all, a list),
// written through core (refused as core refuses, read-only ones not settable), a standard class left alone.
func TestObjectAttributes(t *testing.T) {
	cfg := testConfig()
	cfg.Objects = []ObjectPoint{
		{TagID: "speed", ClassID: 0x64, Instance: 1, Attribute: 1, WireType: "float32", Path: "pump/speed"},
		{TagID: "setpoint", ClassID: 0x64, Instance: 1, Attribute: 2, WireType: "int16", Writable: true, Path: "pump/setpoint"},
		{TagID: "locked", ClassID: 0x64, Instance: 1, Attribute: 3, WireType: "int16", Path: "pump/locked"},
		{TagID: "run", ClassID: 0x300, Instance: 2, Attribute: 5, WireType: "bool", Writable: true, Path: "pump/run"},
	}
	core := &fakeCore{refuse: map[string]cip.GeneralStatus{"run": StatusPrivilege}}
	s, addr := start(t, cfg, core, "")
	c := dial(t, addr)
	b, err := c.GetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 1)
	if err != nil || len(b) != 4 || math.Float32frombits(binary.LittleEndian.Uint32(b)) != 12.5 {
		t.Fatalf("speed %x %v", b, err)
	}
	if all, err := c.GetAttributesAll(ctx5(t), cip.Class(0x64), 1); err != nil || len(all) != 8 || binary.LittleEndian.Uint16(all[4:]) != 40 {
		t.Fatalf("all %x %v", all, err)
	}
	if err := c.SetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 2, binary.LittleEndian.AppendUint16(nil, 55)); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || w[0].tag != "setpoint" || w[0].value != int64(55) || w[0].client != "127.0.0.1" {
		t.Fatalf("writes %+v", w)
	}
	if b, _ := c.GetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 2); binary.LittleEndian.Uint16(b) != 55 {
		t.Fatalf("setpoint after the write %x", b)
	}
	wantStatus(t, c.SetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 3, []byte{1, 0}), cip.StatusAttributeNotSettable)
	wantStatus(t, c.SetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 2, []byte{1}), cip.StatusNotEnoughData)
	wantStatus(t, c.SetAttributeSingle(ctx5(t), cip.Class(0x300), 2, 5, []byte{1}), StatusPrivilege)
	wantStatus(t, c.SetAttributeSingle(ctx5(t), cip.Class(0x64), 0, 1, []byte{1, 0}), cip.StatusAttributeNotSettable)
	if _, err := c.GetAttributeSingle(ctx5(t), cip.Class(0x64), 9, 1); err == nil {
		t.Fatal("an instance that is not there answered")
	}
	// A value that is not good keeps the last good one, and the Identity object reports the fault.
	s.SetValues([]northbound.Value{{ID: "speed", V: 99.0, Q: 0}})
	if b, _ := c.GetAttributeSingle(ctx5(t), cip.Class(0x64), 1, 1); math.Float32frombits(binary.LittleEndian.Uint32(b)) != 12.5 {
		t.Fatalf("a bad value served %x", b)
	}
	// A standard class or a second attribute at the same place is refused before anything is served.
	bad := testConfig()
	bad.Objects = []ObjectPoint{{TagID: "speed", ClassID: 0x01, Instance: 1, Attribute: 1, WireType: "float32"}}
	if _, err := compile(bad); err == nil {
		t.Fatal("the Identity class was taken")
	}
	bad.Objects = []ObjectPoint{{TagID: "speed", ClassID: 0x64, Instance: 1, Attribute: 1, WireType: "float32"}, {TagID: "count", ClassID: 0x64, Instance: 1, Attribute: 1, WireType: "int32"}}
	if _, err := compile(bad); err == nil {
		t.Fatal("two tags at one attribute")
	}
}

// The scanners as the program sees them: an I/O connection open and running; idle (program mode) with its outputs
// held; the outputs last taken are the program's again after its cold start; a connection that ends without a
// Forward_Close (its packets stopped) is a loss, until a connection is open again.
func TestTheScannerIsFollowed(t *testing.T) {
	core := &fakeCore{}
	s, addr := start(t, testConfig(), core, "")
	var mu sync.Mutex
	var seen []ScannerState
	s.OnScanner(func(c ScannerState) { mu.Lock(); seen = append(seen, c); mu.Unlock() })
	last := func() ScannerState { mu.Lock(); defer mu.Unlock(); return seen[len(seen)-1] }
	eventually := func(what string, ok func(ScannerState) bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !ok(last()); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %+v", what, last())
			}
		}
	}
	if c := last(); c.Connections != 0 || c.Run || c.Lost != "" {
		t.Fatalf("before a scanner: %+v", c)
	}
	open := func() (*client.Client, *scanner.IO) {
		c := dial(t, addr)
		sc, err := scanner.New(c, scanner.WithLocalAddr("127.0.0.1:0"))
		if err != nil {
			t.Fatal(err)
		}
		out := make([]byte, 8)
		binary.LittleEndian.PutUint16(out, 77)
		io, err := sc.Open(ctx5(t), scanner.IOConfig{ConfigInstance: 151, ConfigData: binary.LittleEndian.AppendUint32(nil, 5000),
			OutputInstance: 150, InputInstance: 100, OutputSize: 8, InputSize: 16, RPI: 10 * time.Millisecond, Output: out})
		if err != nil {
			t.Fatal(err)
		}
		return c, io
	}
	c, io := open()
	eventually("open and running", func(c ScannerState) bool { return c.Connections == 1 && c.Run && c.Lost == "" })
	waitWrites(t, core, 3)
	io.SetRun(false)
	eventually("idle", func(c ScannerState) bool { return c.Connections == 1 && !c.Run })
	if h := s.Held(); fmt.Sprint(h["setpoint"]) != "77" || fmt.Sprint(h["limit"]) != "5000" {
		t.Fatalf("held %v", h)
	}
	io.SetRun(true)
	eventually("running again", func(c ScannerState) bool { return c.Run })

	// the scanner goes without a Forward_Close: its session gone, its packets stop
	_ = c.Close()
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = io.Close(cctx)
	eventually("lost", func(c ScannerState) bool { return c.Connections == 0 && !c.Run && c.Lost != "" })
	t.Logf("lost: %s", last().Lost)
	if fmt.Sprint(s.Held()["setpoint"]) != "77" {
		t.Fatalf("held after the loss %v", s.Held())
	}
	_, io2 := open()
	defer func() { _ = io2.Close(context.Background()) }()
	eventually("open again", func(c ScannerState) bool { return c.Connections == 1 && c.Run && c.Lost == "" })
}
