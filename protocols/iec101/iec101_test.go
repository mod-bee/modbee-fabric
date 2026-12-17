// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec101

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/server"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "iec-101", func(a string) error {
		_, err := key(a)
		return err
	})
}

func item(id uint32, address string, w pb.WireType, options ...string) *pb.Item {
	it := &pb.Item{ItemId: id, Address: address, WireType: w}
	if len(options) > 0 {
		it.OptionsJson = options[0]
	}
	return it
}

func TestPointsAndFunctionsAreChecked(t *testing.T) {
	for _, it := range []*pb.Item{item(1, "5/100", pb.WireType_BOOL), item(2, "5/delay", pb.WireType_INT64),
		item(3, "65535/clock-sync", pb.WireType_DATETIME), item(4, "5/200", pb.WireType_FLOAT32, `{"command":"setpoint-float","select":"yes"}`)} {
		if _, err := New().Validate(it); err != nil {
			t.Errorf("%s: %v", it.GetAddress(), err)
		}
	}
	for _, it := range []*pb.Item{item(1, "5/file/1/1", pb.WireType_BYTES), item(2, "5/switchover", pb.WireType_INT64),
		item(3, "65535/delay", pb.WireType_INT64), item(4, "5/100", pb.WireType_STRING)} {
		if _, err := New().Validate(it); err == nil {
			t.Errorf("%s as %s was accepted", it.GetAddress(), it.GetWireType())
		}
	}
}

func TestTheSettingsMakeTheLinksParameters(t *testing.T) {
	zero, two := 0, 2
	ok := []Config{
		{Line: line("x"), LinkMode: "balanced", LinkAddressSize: &zero},
		{Line: line("x"), LinkAddressSize: &two, LinkAddress: 65534, CommonAddressSize: 2, CauseSize: 2, ObjectAddressSize: 3},
	}
	for _, c := range ok {
		if _, err := c.params(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := []Config{
		{Line: line("x"), LinkAddressSize: &zero}, // unbalanced needs an address
		{Line: line("x"), LinkAddress: 255},       // all ones of one octet is the broadcast
		{Line: line("x"), LinkMode: "both"},
		{Line: line("x"), ObjectAddressSize: 4},
		{Line: line("")},
	}
	for _, c := range bad {
		if _, err := c.params(); err == nil {
			t.Errorf("%+v was accepted", c)
		}
	}
}

func line(port string) iec60870.Line { return iec60870.Line{SerialPort: port} }

// testStation is a controlled station of the library's own server behind a "serial server" (a TCP listener): points
// 100 (single), 101 (double), 200 (float), a counter at 300, a select-before-operate single command at 500 that
// drives 100, a set point at 502 that drives 200, and the station functions.
type testStation struct {
	mu        sync.Mutex
	ca        asdu.CommonAddr
	point     bool
	setpoint  float32
	selected  bool
	clock     time.Time
	delaySet  bool
	tests     int
	resets    int
	originals []uint8
	srv       *server.Server
	addr      string
}

func (st *testStation) HandleASDU(s *server.Server, a *asdu.ASDU) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.originals = append(st.originals, a.Originator)
	if a.CommonAddr != st.ca && a.CommonAddr != 255 && a.CommonAddr != asdu.Broadcast {
		_ = s.Reject(a, asdu.CauseUnknownCommonAddr)
		return
	}
	switch o := a.First().(type) {
	case asdu.Interrogation:
		_ = s.Confirm(a)
		cause := o.Qualifier.Cause()
		_ = s.Send(asdu.New(cause, st.ca, asdu.SinglePoint{IOA: 100, Value: st.point}))
		_ = s.Send(asdu.New(cause, st.ca, asdu.DoublePoint{IOA: 101, Value: asdu.DoubleOn}))
		_ = s.Send(asdu.New(cause, st.ca, asdu.MeasuredFloat{IOA: 200, Value: st.setpoint, Quality: asdu.QualityNotTopical}))
		_ = s.Terminate(a)
	case asdu.CounterInterrogation:
		_ = s.Confirm(a)
		if o.Freeze == asdu.FreezeRead {
			_ = s.Send(asdu.New(o.Cause(), st.ca, asdu.IntegratedTotal{IOA: 300, Value: 123456, Sequence: 1}))
			_ = s.Terminate(a)
		}
	case asdu.Read:
		_ = s.Reject(a, asdu.CauseUnknownIOA)
	case asdu.SingleCommand:
		if o.IOA != 500 {
			_ = s.Reject(a, asdu.CauseUnknownIOA)
			return
		}
		switch {
		case a.Cause == asdu.CauseDeactivation:
			st.selected = false
			_ = s.Confirm(a)
		case o.Select:
			st.selected = true
			_ = s.Confirm(a)
		case !st.selected:
			_ = s.Negative(a)
		default:
			st.selected = false
			st.point = o.Value
			_ = s.Confirm(a)
			_ = s.Send(asdu.New(asdu.CauseReturnRemote, st.ca, asdu.SinglePoint{IOA: 100, Value: o.Value}))
			_ = s.Terminate(a)
		}
	case asdu.SetpointFloat:
		st.setpoint = o.Value
		_ = s.Confirm(a)
		_ = s.Send(asdu.New(asdu.CauseReturnRemote, st.ca, asdu.MeasuredFloat{IOA: 200, Value: o.Value}))
		_ = s.Terminate(a)
	case asdu.ClockSync:
		st.clock = o.Time.Time
		_ = s.Confirm(a)
	case asdu.DelayAcquisition:
		if a.Cause == asdu.CauseSpontaneous {
			st.delaySet = true
			return
		}
		r := a.Reply(asdu.CauseActivationCon, false)
		r.Objects = []asdu.InformationObject{asdu.DelayAcquisition{Delay: (o.Delay + 5) % 60000}}
		_ = s.Send(r)
	case asdu.TestCommand:
		st.tests++
		_ = s.Confirm(a)
	case asdu.ResetProcess:
		st.resets++
		_ = s.Confirm(a)
	default:
		_ = s.Reject(a, asdu.CauseUnknownType)
	}
}

// startStation serves one connection of a controlled station with these parameters on a TCP listener.
func startStation(t *testing.T, p iec101.Params, ca asdu.CommonAddr) *testStation {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	st := &testStation{ca: ca, addr: l.Addr().String()}
	go func() {
		c, err := l.Accept()
		_ = l.Close()
		if err != nil {
			return
		}
		s, err := server.New(c, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, Handler: st, RetryInterval: 50 * time.Millisecond})
		if err != nil {
			_ = c.Close()
			return
		}
		st.mu.Lock()
		st.srv = s
		st.mu.Unlock()
	}()
	t.Cleanup(func() {
		_ = l.Close()
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.srv != nil {
			_ = st.srv.Close()
		}
	})
	return st
}

func (st *testStation) stop() {
	st.mu.Lock()
	defer st.mu.Unlock()
	_ = st.srv.Close()
}

func dial(t *testing.T, st *testStation, extra map[string]any) drv.Conn {
	t.Helper()
	host, port, _ := net.SplitHostPort(st.addr)
	cfg := map[string]any{"transport": "tcp", "host": host, "port": json.Number(port), "linkAddress": 3, "ownAddress": 1,
		"linkTimeoutMs": 200, "pollMs": 10, "timeoutMs": 3000}
	for k, v := range extra {
		cfg[k] = v
	}
	b, _ := json.Marshal(cfg)
	c, err := New().Dial(context.Background(), string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func readOne(t *testing.T, c drv.Conn, it *pb.Item) *pb.Value {
	t.Helper()
	v, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	return v[0]
}

func writeOne(c drv.Conn, it *pb.Item, v *pb.Value) *pb.WriteStatus {
	st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: v}})
	return st[0]
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func params(mode iec101.Mode) iec101.Params {
	p := iec101.DefaultParams()
	p.Mode = mode
	p.Link.Timeout = 200 * time.Millisecond
	return p
}

// In both transmissions: the points an interrogation reports read with their quality, commands are written select
// then execute and read back from their return information, and every station function runs.
func TestAStationOnBothTransmissions(t *testing.T) {
	for _, mode := range []string{"unbalanced", "balanced"} {
		t.Run(mode, func(t *testing.T) {
			m := iec101.ModeUnbalanced
			if mode == "balanced" {
				m = iec101.ModeBalanced
			}
			st := startStation(t, params(m), 5)
			c := dial(t, st, map[string]any{"linkMode": mode, "clockSync": "connect", "clockDelay": true})

			if v := readOne(t, c, item(1, "5/100", pb.WireType_BOOL)); v.GetQuality() != drv.QualityGood || v.GetB() {
				t.Fatalf("5/100: %v", v)
			}
			if v := readOne(t, c, item(2, "5/101", pb.WireType_UINT8)); v.GetU() != 2 {
				t.Fatalf("5/101: %v", v)
			}
			if v := readOne(t, c, item(3, "5/200", pb.WireType_FLOAT32)); v.GetQuality() != drv.QualityStale {
				t.Fatalf("5/200 is not topical: %v", v)
			}
			// The clock was set on connecting, the line's delay measured and sent first.
			eventually(t, "the clock synchronisation", func() bool {
				st.mu.Lock()
				defer st.mu.Unlock()
				return !st.clock.IsZero() && st.delaySet
			})

			if w := writeOne(c, item(4, "5/100", pb.WireType_BOOL, `{"commandAddress":500,"select":"yes"}`), drv.ToValue(4, true, 0)); !w.GetOk() {
				t.Fatalf("select and execute: %s", w.GetError())
			}
			eventually(t, "the return information", func() bool { return readOne(t, c, item(1, "5/100", pb.WireType_BOOL)).GetB() })
			if w := writeOne(c, item(4, "5/100", pb.WireType_BOOL, `{"commandAddress":500,"select":"no"}`), drv.ToValue(4, false, 0)); w.GetOk() {
				t.Fatal("a direct execute the station refuses was taken")
			}
			if w := writeOne(c, item(5, "5/200", pb.WireType_FLOAT32, `{"commandAddress":502,"command":"setpoint-float"}`), drv.ToValue(5, 42.5, 0)); !w.GetOk() {
				t.Fatalf("set point: %s", w.GetError())
			}

			for _, f := range []string{"5/interrogation", "5/counter-interrogation", "5/test", "5/reset-process", "5/delay", "65535/clock-sync"} {
				if w := writeOne(c, item(6, f, pb.WireType_INT64), drv.ToValue(6, int64(1), 0)); !w.GetOk() && f != "5/counter-interrogation" {
					t.Errorf("%s: %s", f, w.GetError())
				}
				if v := readOne(t, c, item(6, f, pb.WireType_INT64)); f != "5/counter-interrogation" && v.GetQuality() != drv.QualityGood {
					t.Errorf("%s does not read as when it completed: %v", f, v)
				}
			}
			if w := writeOne(c, item(7, "5/counter-interrogation", pb.WireType_INT64), drv.ToValue(7, int64(0), 0)); !w.GetOk() {
				t.Fatalf("counter interrogation: %s", w.GetError())
			}
			if v := readOne(t, c, item(8, "5/300", pb.WireType_INT32)); v.GetI() != 123456 {
				t.Fatalf("5/300: %v", v)
			}
			st.mu.Lock()
			tests, resets := st.tests, st.resets
			st.mu.Unlock()
			if tests != 1 || resets != 1 {
				t.Fatalf("tests %d, resets %d", tests, resets)
			}
			if id, err := c.Identity(context.Background()); err != nil {
				t.Fatalf("identity: %v", err)
			} else if want := "link up, " + mode; !strings.Contains(id, want) {
				t.Fatalf("identity %q", id)
			}
		})
	}
}

// The field sizes are the connection's: two-octet causes carry its originator, a one-octet common address broadcasts
// at 255, and an object address beyond its size reads bad.
func TestTheFieldSizesAreTheConnections(t *testing.T) {
	p := params(iec101.ModeUnbalanced)
	p.ASDU = asdu.Params{CauseSize: 2, CommonAddrSize: 1, IOASize: 1}
	st := startStation(t, p, 5)
	c := dial(t, st, map[string]any{"causeSize": 2, "commonAddressSize": 1, "objectAddressSize": 1, "originator": 7})
	if v := readOne(t, c, item(1, "5/100", pb.WireType_BOOL)); v.GetQuality() != drv.QualityGood {
		t.Fatalf("5/100: %v", v)
	}
	if v := readOne(t, c, item(2, "5/300", pb.WireType_INT32)); v.GetQuality() != drv.QualityBad {
		t.Fatalf("an object address beyond one octet read: %v", v)
	}
	if w := writeOne(c, item(3, "65535/interrogation", pb.WireType_INT64), drv.ToValue(3, int64(0), 0)); !w.GetOk() {
		t.Fatalf("broadcast interrogation: %s", w.GetError())
	}
	if v := readOne(t, c, item(3, "65535/interrogation", pb.WireType_INT64)); v.GetQuality() != drv.QualityGood {
		t.Fatalf("the broadcast interrogation does not read as done: %v", v)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, oa := range st.originals {
		if oa != 7 {
			t.Fatalf("the station received originators %v", st.originals)
		}
	}
}

// A station that stops answering fails the connection, and the SDK opens the line again.
func TestALostStationFailsTheConnection(t *testing.T) {
	st := startStation(t, params(iec101.ModeUnbalanced), 5)
	c := dial(t, st, nil)
	readOne(t, c, item(1, "5/100", pb.WireType_BOOL))
	st.stop()
	select {
	case <-c.(drv.Watcher).Failed():
	case <-time.After(10 * time.Second):
		t.Fatal("the lost station was not noticed")
	}
}

// A station that is not on the line is an error of the dial, which names the link address.
func TestNoStationIsADialError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err == nil {
			time.Sleep(3 * time.Second)
			_ = c.Close()
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	_, err = New().Dial(context.Background(), `{"transport":"tcp","host":"`+host+`","port":`+port+`,"linkAddress":9,"linkTimeoutMs":100,"timeoutMs":1000}`)
	if err == nil || !strings.Contains(err.Error(), "link address 9") {
		t.Fatalf("dial: %v", err)
	}
}

// A second dial with the same settings (a browse while the connection runs) shares the open line: the station has one
// controlling station. The line closes with its last user.
func TestASecondDialSharesTheLine(t *testing.T) {
	st := startStation(t, params(iec101.ModeUnbalanced), 5)
	first := dial(t, st, nil)
	second := dial(t, st, nil)
	if v := readOne(t, second, item(1, "5/100", pb.WireType_BOOL)); v.GetQuality() != drv.QualityGood {
		t.Fatalf("through the shared line: %v", v)
	}
	_ = second.Close()
	if v := readOne(t, first, item(1, "5/100", pb.WireType_BOOL)); v.GetQuality() != drv.QualityGood {
		t.Fatalf("after the second user left: %v", v)
	}
}
