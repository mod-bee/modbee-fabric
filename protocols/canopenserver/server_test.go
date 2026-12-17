// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopenserver

import (
	"bytes"
	"context"
	"errors"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/eds"
	"github.com/otfabric/go-canopen/master"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type write struct {
	tag    string
	value  any
	client string
}

type fakeWriter struct {
	mu     sync.Mutex
	writes []write
	refuse map[string]bool
}

func (f *fakeWriter) Write(_ context.Context, tag string, v any, who string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, write{tag, v, who})
	if f.refuse[tag] {
		return false, errors.New("Out of the tag's write range.")
	}
	return false, nil
}

func (f *fakeWriter) taken() []write {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

const nodeID = 5

func testConfig() Config {
	return Config{Version: 1, Link: canlink.Link{Transport: "socketcan", Interface: "vtest"}, NodeID: nodeID, VendorID: 0x4D42,
		ProductCode: 7, DeviceName: "gateway", HeartbeatMs: 100, Emergency: true, TPDOType: 255,
		Points: []Point{
			{TagID: "t1", Path: "Pump/speed", DataType: "float", Index: 0x2000, Type: "REAL32", Writable: true, PDO: "T1"},
			{TagID: "t2", Path: "Pump/count", DataType: "int", Index: 0x2001, Type: "UNSIGNED16", PDO: "T1"},
			{TagID: "t3", Path: "Pump/set/limit", DataType: "int", Index: 0x2100, SubIndex: 1, Type: "INTEGER32", Writable: true, PDO: "R1"},
			{TagID: "t4", Path: "Pump/set/run", DataType: "bool", Index: 0x2100, SubIndex: 2, Type: "BOOLEAN", Writable: true},
			{TagID: "t5", Path: "Pump/name", DataType: "string", Index: 0x2200, Type: "VISIBLE_STRING"},
		}}
}

func start(t *testing.T, cfg Config) (*Server, *fakeWriter, *master.Master, *canbus.Bus) {
	t.Helper()
	vb := virtual.New(virtual.Config{Name: "vtest"})
	t.Cleanup(func() { _ = vb.Close() })
	w := &fakeWriter{refuse: map[string]bool{"t3": true}}
	s := New(w, filepath.Join(t.TempDir(), "store"), t.Logf)
	s.open = func(context.Context, canlink.Link, string) (canbus.Transport, error) { return vb.Open() }
	s.up = func(canlink.Link) error { return nil }
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "t1", V: 12.5, Q: 192}, {ID: "t2", V: 7.0, Q: 192}, {ID: "t3", V: -40.0, Q: 192},
		{ID: "t4", V: true, Q: 192}, {ID: "t5", V: "north", Q: 192}})
	p, _ := vb.Open()
	mb, err := canbus.NewBus(p)
	if err != nil {
		t.Fatal(err)
	}
	m, err := master.New(mb)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	p2, _ := vb.Open()
	raw, _ := canbus.NewBus(p2)
	t.Cleanup(func() { _ = raw.Close() })
	since := time.Now()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := m.WaitBootUp(ctx, nodeID, since); err != nil {
		t.Fatal(err)
	}
	return s, w, m, raw
}

func abortOf(err error) canopen.AbortCode {
	var a canopen.AbortCode
	if errors.As(err, &a) {
		return a
	}
	return 0
}

func TestNode_SDOReadsWritesAndRefusals(t *testing.T) {
	s, w, m, _ := start(t, testConfig())
	ctx := t.Context()
	c, err := m.SDO(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.ReadValue(ctx, 0x2000, 0, canopen.Real32); err != nil || v != float32(12.5) {
		t.Fatalf("speed %v %v", v, err)
	}
	if v, err := c.ReadValue(ctx, 0x2100, 2, canopen.Boolean); err != nil || v != true {
		t.Fatalf("run %v %v", v, err)
	}
	if v, err := c.ReadString(ctx, 0x2200, 0); err != nil || v != "north" {
		t.Fatalf("name %v %v", v, err)
	}
	if n, err := c.ReadUint(ctx, 0x2100, 0); err != nil || n != 2 {
		t.Fatalf("record's highest sub-index %v %v", n, err)
	}
	if v, err := c.ReadString(ctx, 0x1008, 0); err != nil || v != "gateway" {
		t.Fatalf("device name %v %v", v, err)
	}
	// A writable row: core gets the tag, the value and the node.
	if err := c.WriteValue(ctx, 0x2000, 0, canopen.Real32, float32(30.25)); err != nil {
		t.Fatal(err)
	}
	if got := w.taken(); len(got) != 1 || got[0].tag != "t1" || got[0].value != 30.25 || got[0].client != "node 5 SDO" {
		t.Fatalf("writes %+v", got)
	}
	// Read-only: refused by its access right, never reaching core. Refused by core: 0x08000020.
	if err := c.WriteValue(ctx, 0x2001, 0, canopen.Unsigned16, uint16(1)); abortOf(err) != canopen.AbortReadOnly {
		t.Fatalf("read-only write: %v", err)
	}
	if err := c.WriteValue(ctx, 0x2100, 1, canopen.Integer32, int32(9)); abortOf(err) != canopen.AbortTransfer {
		t.Fatalf("refused write: %v", err)
	}
	if got := w.taken(); len(got) != 1 || got[0].tag != "t3" || got[0].client != "node 5 SDO" { // mapped in RPDO 1, written by SDO
		t.Fatalf("writes %+v", got)
	}
	if v, err := c.ReadValue(ctx, 0x2100, 1, canopen.Integer32); err != nil || v != int64(-40) {
		t.Fatalf("refused write changed the value: %v %v", v, err)
	}
	// An object the map does not hold.
	if _, err := c.ReadUint(ctx, 0x2300, 0); abortOf(err) != canopen.AbortNoObject {
		t.Fatalf("unmapped: %v", err)
	}
	// A value that is not good: no data available, and an emergency until it is good again.
	s.SetValues([]northbound.Value{{ID: "t2", V: 7.0, Q: 522}})
	if _, err := c.ReadUint(ctx, 0x2001, 0); abortOf(err) != canopen.AbortNoData {
		t.Fatalf("bad value read: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if e, ok := m.LastEMCY(nodeID); ok && e.Code == 0xFF02 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no emergency for the bad value")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := s.Status(); len(st.Emergencies) != 1 || st.Emergencies[0] != "0xFF02" || st.NodeID != nodeID {
		t.Fatalf("status %+v", st)
	}
	s.SetValues([]northbound.Value{{ID: "t2", V: 8.0, Q: 192}})
	if n, err := c.ReadUint(ctx, 0x2001, 0); err != nil || n != 8 {
		t.Fatalf("good again %v %v", n, err)
	}
	if st := s.Status(); len(st.Emergencies) != 0 {
		t.Fatalf("emergency not cleared %+v", st)
	}
}

func TestNode_PDOsAndNMT(t *testing.T) {
	s, w, m, raw := start(t, testConfig())
	ctx := t.Context()
	sub, err := raw.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := m.StartNode(ctx, nodeID); err != nil {
		t.Fatal(err)
	}
	// An event-driven TPDO 1 (0x185) carries speed (REAL32) and count (UNSIGNED16) on a change.
	s.SetValues([]northbound.Value{{ID: "t1", V: 99.5, Q: 192}})
	want := append(f32(99.5), 7, 0)
	if !waitFrame(t, sub, 0x185, want) {
		t.Fatal("no TPDO with the change")
	}
	// RPDO 1 (0x205) writes limit through core (refused there: the dictionary keeps its value).
	if err := raw.Send(ctx, mustFrame(t, 0x205, []byte{100, 0, 0, 0})); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := w.taken()
		if len(got) == 1 && got[0].tag == "t3" && got[0].value == int64(100) && got[0].client == "node 5 RPDO 1" {
			break
		}
		if len(got) > 0 || time.Now().After(deadline) {
			t.Fatalf("RPDO writes %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := s.Status(); st.State != canopen.StateOperational.String() {
		t.Fatalf("state %+v", st)
	}
	// A heartbeat (0x705) in Operational (0x05).
	if !waitFrame(t, sub, 0x705, []byte{0x05}) {
		t.Fatal("no heartbeat")
	}
}

func TestNode_NewMapInPlaceAndEDS(t *testing.T) {
	s, _, m, _ := start(t, testConfig())
	ctx := t.Context()
	cfg := testConfig()
	cfg.Version = 2
	cfg.Points = append(cfg.Points[1:], Point{TagID: "t6", Path: "Pump/flow", DataType: "float", Index: 0x2300, Type: "REAL64"})
	s.SetValues([]northbound.Value{{ID: "t6", V: math.Pi, Q: 192}})
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	c, _ := m.SDO(nodeID)
	if v, err := c.ReadValue(ctx, 0x2300, 0, canopen.Real64); err != nil || v != math.Pi {
		t.Fatalf("new object %v %v", v, err)
	}
	if _, err := c.ReadUint(ctx, 0x2000, 0); abortOf(err) != canopen.AbortNoObject {
		t.Fatalf("dropped object: %v", err)
	}
	f, err := eds.ParseBytes(s.EDS())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_ = eds.Write(&buf, f)
	if !bytes.Contains(buf.Bytes(), []byte("[2300]")) || bytes.Contains(buf.Bytes(), []byte("[2000]")) {
		t.Fatal("the EDS does not follow the map")
	}
}

func TestConfig_Problems(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"node":        func(c *Config) { c.NodeID = 0 },
		"type":        func(c *Config) { c.Points[0].Type = "DOMAIN" },
		"index":       func(c *Config) { c.Points[0].Index = 0x1000 },
		"duplicate":   func(c *Config) { c.Points[1].Index = 0x2000 },
		"var+record":  func(c *Config) { c.Points[1].Index, c.Points[1].SubIndex = 0x2100, 0 },
		"pdo":         func(c *Config) { c.Points[0].PDO = "X1" },
		"text in pdo": func(c *Config) { c.Points[4].PDO = "T2" },
		"rpdo ro":     func(c *Config) { c.Points[1].PDO = "R2" },
		"pdo full": func(c *Config) {
			for i := range c.Points[:4] {
				c.Points[i].Type, c.Points[i].PDO, c.Points[i].Writable = "REAL64", "T3", true
			}
		},
		"tx type": func(c *Config) { c.TPDOType = 250 },
		"link":    func(c *Config) { c.Link.Interface = "" },
	} {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := cfg.compile(); err == nil {
			t.Errorf("%s: no problem", name)
		}
	}
	if _, err := encode(canopen.Unsigned8, 300.0); err == nil {
		t.Error("300 fits UNSIGNED8")
	}
	if _, err := encode(canopen.Integer16, 1.5); err == nil {
		t.Error("1.5 is an integer")
	}
}

func f32(x float32) []byte {
	b, _ := canopen.Encode(canopen.Real32, x)
	return b
}

func mustFrame(t *testing.T, id uint32, data []byte) *canbus.Frame {
	f, err := canbus.NewStandard(canbus.ID(id), data)
	if err != nil {
		t.Fatal(err)
	}
	return &f
}

func waitFrame(t *testing.T, sub *canbus.Subscription, id uint32, data []byte) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		f, err := sub.Receive(ctx)
		if err != nil {
			return false
		}
		if uint32(f.ID) == id && bytes.Equal(f.Payload(), data) {
			return true
		}
	}
}
