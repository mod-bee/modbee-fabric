// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canserver

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"
	"github.com/otfabric/go-canbus/virtual"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const dbc = `VERSION ""

BO_ 768 Drive: 8 Gateway
 SG_ Speed : 0|16@1+ (0.125,0) [0|8031.875] "rpm" Device
 SG_ Running : 16|1@1+ (1,0) [0|1] "" Device

BA_DEF_ BO_ "GenMsgCycleTime" INT 0 65535;
BA_ "GenMsgCycleTime" BO_ 768 50;
`

type write struct {
	tag    string
	value  any
	client string
}

type fakeWriter struct {
	mu     sync.Mutex
	writes []write
	refuse map[string]bool
	// slow, when set, is how long core takes to take a value.
	slow func(tag string, v any) time.Duration
}

func (f *fakeWriter) Write(_ context.Context, tag string, v any, who string) error {
	f.mu.Lock()
	slow := f.slow
	f.mu.Unlock()
	if slow != nil {
		time.Sleep(slow(tag, v))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, write{tag, v, who})
	if f.refuse[tag] {
		return errors.New("Out of the tag's write range.")
	}
	return nil
}

func (f *fakeWriter) wait(t *testing.T, n int) []write {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		if len(f.writes) >= n || time.Now().After(deadline) {
			out := f.writes
			f.writes = nil
			f.mu.Unlock()
			return out
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
}

func testConfig() Config {
	return Config{Version: 1, Link: canlink.Link{Transport: "socketcan", Interface: "vtest"}, Frames: "fd", Database: dbc,
		Points: []Point{
			{TagID: "t1", Path: "Pump/pressure", DataType: "float", Address: "0x123:0", WireType: "float32", Direction: dirTransmit, Send: sendChange},
			{TagID: "t2", Path: "Pump/count", DataType: "int", Address: "0x123:4", WireType: "uint16", Direction: dirTransmit, Send: sendChange},
			{TagID: "t3", Path: "Drive/speed", DataType: "float", Address: "Drive.Speed", Direction: dirTransmit, Send: sendCycle},
			{TagID: "t4", Path: "Drive/running", DataType: "bool", Address: "Drive.Running", Direction: dirTransmit, Send: sendCycle},
			{TagID: "t5", Path: "Pump/status", DataType: "int", Address: "0x18FEF100:0", WireType: "uint32", ByteOrder: "big", Direction: dirTransmit, Send: sendRequest},
			{TagID: "t6", Path: "Pump/setpoint", DataType: "int", Address: "0x310:0", WireType: "int16", Direction: dirReceive},
			{TagID: "t7", Path: "Pump/limit", DataType: "int", Address: "0x310:2", WireType: "uint16", Direction: dirReceive},
			{TagID: "t8", Path: "Pump/vin", DataType: "string", Address: "isotp:0x7E8/0x7E0", WireType: "bytes", Direction: dirTransmit, Send: sendRequest},
		}}
}

func start(t *testing.T, cfg Config) (*Server, *fakeWriter, *virtual.Bus, *canbus.Bus) {
	t.Helper()
	vb := virtual.New(virtual.Config{Name: "vtest"})
	t.Cleanup(func() { _ = vb.Close() })
	w := &fakeWriter{refuse: map[string]bool{"t7": true}}
	s := New(w, t.Logf)
	s.open = func(context.Context, canlink.Link, string) (canbus.Transport, error) { return vb.Open() }
	s.up = func(canlink.Link) error { return nil }
	s.manage = func(canlink.Link, string, can.Managed) error { return nil }
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "t1", V: 2.5, Q: 192}, {ID: "t2", V: 7.0, Q: 192}, {ID: "t3", V: 1500.0, Q: 192},
		{ID: "t4", V: true, Q: 192}, {ID: "t5", V: 305419896.0, Q: 192}, {ID: "t8", V: "WVWZZZ1JZ3W386752", Q: 192}})
	p, _ := vb.Open()
	peer, err := canbus.NewBus(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, w, vb, peer
}

func next(t *testing.T, sub *canbus.Subscription, id uint32, within time.Duration) (canbus.Frame, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	for {
		f, err := sub.Receive(ctx)
		if err != nil {
			return canbus.Frame{}, false
		}
		if uint32(f.ID) == id && !f.IsRemote() {
			return f, true
		}
	}
}

func TestTransmitter_SendsOnChangeCycleAndRequest(t *testing.T) {
	s, _, _, peer := start(t, testConfig())
	sub, _ := peer.Subscribe()
	defer sub.Close()
	// On a change: 0x123 with the float and the count.
	s.SetValues([]northbound.Value{{ID: "t1", V: 3.0, Q: 192}})
	f, ok := next(t, sub, 0x123, 2*time.Second)
	if !ok || !bytes.Equal(f.Payload()[:6], []byte{0, 0, 0x40, 0x40, 7, 0}) {
		t.Fatalf("on change: %v %v", f, ok)
	}
	// Every 50 ms (the database's cycle time): the Drive message, its signals encoded (1500 rpm = 12000 raw).
	f, ok = next(t, sub, 0x300, 2*time.Second)
	if !ok || f.Payload()[0] != 0xE0 || f.Payload()[1] != 0x2E || f.Payload()[2]&1 != 1 {
		t.Fatalf("cyclic: %v %v", f, ok)
	}
	// On request: a remote frame for 0x18FEF100 is answered (big-endian 0x12345678).
	rtr, _ := canbus.NewRemote(0x18FEF100, true, 4)
	if err := peer.Send(t.Context(), &rtr); err != nil {
		t.Fatal(err)
	}
	f, ok = next(t, sub, 0x18FEF100, 2*time.Second)
	if !ok || !bytes.Equal(f.Payload()[:4], []byte{0x12, 0x34, 0x56, 0x78}) {
		t.Fatalf("on request: %v %v", f, ok)
	}
	if st := s.Status(); st.Answered < 1 || st.Sent < 3 {
		t.Fatalf("status %+v", st)
	}
	// A value that is not good holds its frame back.
	s.SetValues([]northbound.Value{{ID: "t5", V: 1.0, Q: 522}})
	if err := peer.Send(t.Context(), &rtr); err != nil {
		t.Fatal(err)
	}
	if _, ok := next(t, sub, 0x18FEF100, 300*time.Millisecond); ok {
		t.Fatal("a frame with a bad value was sent")
	}
	if s.Status().Held == 0 {
		t.Fatal("not counted as held")
	}
}

func TestTransmitter_ReceivesAndAnswersISOTP(t *testing.T) {
	_, w2, _, peer2 := start(t, testConfig())
	in, _ := canbus.NewStandard(0x310, []byte{0x9C, 0xFF, 10, 0})
	if err := peer2.Send(t.Context(), &in); err != nil {
		t.Fatal(err)
	}
	got := w2.wait(t, 2)
	if len(got) != 2 {
		t.Fatalf("writes %+v", got)
	}
	byTag := map[string]write{}
	for _, g := range got {
		byTag[g.tag] = g
	}
	if byTag["t6"].value != int64(-100) || byTag["t6"].client != "0x310" || byTag["t7"].value != uint64(10) {
		t.Fatalf("writes %+v", got)
	}
	// The same frame again writes nothing; a change writes the changed value (and the refused one again).
	_ = peer2.Send(t.Context(), &in)
	if got := w2.wait(t, 1); len(got) != 1 || got[0].tag != "t7" {
		t.Fatalf("repeat writes %+v", got)
	}
	// ISO-TP: a request on 0x7E0 is answered with the VIN on 0x7E8, in segments.
	conn, err := isotp.Dial(peer2, isotp.Config{TxID: 0x7E0, RxID: 0x7E8})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := conn.Send(ctx, []byte{0x09, 0x02}); err != nil {
		t.Fatal(err)
	}
	msg, err := conn.Receive(ctx)
	if err != nil || string(msg) != "WVWZZZ1JZ3W386752" {
		t.Fatalf("ISO-TP answer %q %v", msg, err)
	}
}

func TestTransmitter_NewMapOnTheOpenBus(t *testing.T) {
	s, _, _, peer := start(t, testConfig())
	sub, _ := peer.Subscribe()
	defer sub.Close()
	cfg := testConfig()
	cfg.Version = 2
	cfg.Points = append(cfg.Points, Point{TagID: "t9", Path: "Pump/flow", DataType: "float", Address: "0x124:0", WireType: "float64", Direction: dirTransmit, Send: sendCycle, PeriodMs: 20})
	s.SetValues([]northbound.Value{{ID: "t9", V: 1.5, Q: 192}})
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if f, ok := next(t, sub, 0x124, 2*time.Second); !ok || !bytes.Equal(f.Payload(), []byte{0, 0, 0, 0, 0, 0, 0xF8, 0x3F}) {
		t.Fatalf("new row %v %v", f, ok)
	}
	if s.Version() != 2 {
		t.Fatal("version")
	}
}

func TestConfig_Problems(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"address":   func(c *Config) { c.Points[0].Address = "nowhere" },
		"bus point": func(c *Config) { c.Points[0].Address, c.Points[0].Direction = "bus:state", dirReceive },
		"signal":    func(c *Config) { c.Points[2].Address = "Drive.Torque" },
		"no db":     func(c *Config) { c.Database = "" },
		"both ways": func(c *Config) { c.Points[5].Address = "0x123:6" },
		"fd message": func(c *Config) {
			c.Frames = "classic"
			c.Database = strings.Replace(dbc, "BO_ 768 Drive: 8", "BO_ 768 Drive: 12", 1)
		},
		"send":      func(c *Config) { c.Points[0].Send = "sometimes" },
		"direction": func(c *Config) { c.Points[0].Direction = "sideways" },
		"no period": func(c *Config) { c.Points[0].Send = sendCycle },
		"xl":        func(c *Config) { c.Points[0].Address = "xl:0x123:0" },
		"frames":    func(c *Config) { c.Frames = "fast" },
	} {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := cfg.compile(); err == nil {
			t.Errorf("%s: no problem", name)
		}
	}
}
