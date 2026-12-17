// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103server

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type fakeCore struct {
	mu     sync.Mutex
	writes map[string]any
}

func (c *fakeCore) Write(_ context.Context, tagID string, v any, _ string) (iec60870server.WriteResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tagID == "locked" {
		return iec60870server.WriteResult{Error: "read-only"}, nil
	}
	c.writes[tagID] = v
	return iec60870server.WriteResult{OK: true, Value: v, Quality: 192}, nil
}

func (c *fakeCore) written(id string) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes[id]
}

var testMap = []Point{
	{TagID: "ar", Path: "Relay/autoreclose", DataType: "bool", Kind: KindIndication, Fun: 160, Inf: 16, Writable: true},
	{TagID: "trip", Path: "Relay/trip", DataType: "bool", Kind: KindIndication, Fun: 160, Inf: 68},
	{TagID: "il1", Path: "Relay/IL1", DataType: "float", Kind: KindMeasurand, Fun: 160, Inf: 148, Position: 1, Scale: 1200},
	{TagID: "f", Path: "Relay/f", DataType: "float", Kind: KindMeasurand, Fun: 160, Inf: 148, Position: 9, Scale: 60},
	{TagID: "pickup", Path: "Relay/pickup", DataType: "float", Kind: KindGeneric, Group: 1, Entry: 2, Writable: true},
	{TagID: "name", Path: "Relay/name", DataType: "string", Kind: KindGeneric, Group: 1, Entry: 4},
	{TagID: "il1", Path: "Relay/IL1", DataType: "float", Kind: KindChannel, Channel: 1, Scale: 1200},
}

func station(t *testing.T, cfg Config) (*Server, *client.Client, *fakeCore, chan *iec103.ASDU) {
	t.Helper()
	core := &fakeCore{writes: map[string]any{}}
	s := New(core, t.Logf)
	cfg.Line = iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}
	cfg.LinkAddress, cfg.FunctionType, cfg.Manufacturer = 1, 160, "MODBEE"
	if cfg.Points == nil {
		cfg.Points = testMap
	}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "ar", V: true, Q: 192}, {ID: "trip", V: false, Q: 192}, {ID: "il1", V: 600.0, Q: 192},
		{ID: "f", V: 50.0, Q: 192}, {ID: "pickup", V: 1.5, Q: 192}, {ID: "name", V: "FEEDER 1", Q: 192}})
	ctx, cancel := context.WithCancel(context.Background())
	go s.measurands(ctx)
	go s.rec.run(ctx)
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { s.serve(a, "test"); close(done) }()
	got := make(chan *iec103.ASDU, 256)
	c, err := client.New(b, client.Config{LinkAddr: 1, NoInitGI: true, NoInitTimeSync: true, PollInterval: 20 * time.Millisecond, Handler: func(x *iec103.ASDU) { got <- x }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = c.Close(); _ = a.Close(); <-done })
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := c.WaitUp(wctx); err != nil {
		t.Fatal(err)
	}
	return s, c, core, got
}

func wait(t *testing.T, got chan *iec103.ASDU, want func(*iec103.ASDU) bool) *iec103.ASDU {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case a := <-got:
			if want(a) {
				return a
			}
		case <-deadline:
			t.Fatal("not received")
			return nil
		}
	}
}

func TestInterrogationCommandsMeasurandsAndEvents(t *testing.T) {
	s, c, core, got := station(t, Config{Compatibility: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The identification the reset queued comes with the first polls of class 1.
	id := c.Identification()
	for deadline := time.Now().Add(3 * time.Second); id == nil && time.Now().Before(deadline); id = c.Identification() {
		time.Sleep(10 * time.Millisecond)
	}
	if id == nil || id.Body.(iec103.Identification).Manufacturer() != "MODBEE  " {
		t.Errorf("identification %v", id)
	}
	gi, err := c.Interrogate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	states := map[iec103.InfoNumber]iec103.DPI{}
	for _, a := range gi {
		if tt, ok := a.Body.(iec103.TimeTagged); ok {
			states[a.Inf] = tt.DPI
		}
	}
	if states[16] != iec103.DPIOn || states[68] != iec103.DPIOff {
		t.Errorf("general interrogation %v", states)
	}
	if err := c.Command(ctx, 160, 16, iec103.DPIOff); err != nil {
		t.Fatal(err)
	}
	if v := core.written("ar"); v != false {
		t.Errorf("written %v", v)
	}
	wait(t, got, func(a *iec103.ASDU) bool { return a.Cause == iec103.CauseRemoteOperation && a.Inf == 16 })
	if err := c.Command(ctx, 160, 68, iec103.DPIOn); err == nil {
		t.Error("a command to an indication that is not writable was acknowledged")
	}
	m := wait(t, got, func(a *iec103.ASDU) bool { return a.Type == iec103.TypeMeasurands2 })
	vals := m.Body.(iec103.Measurands).Values
	if len(vals) != 9 || vals[0].Error || vals[0].Value() < 0.49 || vals[0].Value() > 0.51 || !vals[1].Error {
		t.Errorf("measurands %+v", vals)
	}
	s.SetValues([]northbound.Value{{ID: "trip", V: true, Q: 192}})
	wait(t, got, func(a *iec103.ASDU) bool { return a.Cause == iec103.CauseSpontaneous && a.Inf == 68 })
	if _, err := c.ClockSync(ctx, time.Now()); err != nil {
		t.Error(err)
	}
	if st := s.Status(); st.LastClockSync == nil || st.Commands != 1 {
		t.Errorf("status %+v", st)
	}
}

func TestGenericServices(t *testing.T) {
	_, c, core, _ := station(t, Config{Compatibility: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.ReadEntry(ctx, iec103.GIN{Group: 1, Entry: 2}, iec103.KODActualValue)
	if err != nil || res.Cause != iec103.CauseGenericReadValid {
		t.Fatalf("read: %+v %v", res, err)
	}
	if f, _ := res.Sets[0].Value.Float(0); f != 1.5 {
		t.Errorf("read %v", f)
	}
	if _, err := c.GenericWrite(ctx, iec103.InfWriteExecute, iec103.DataSet{GIN: iec103.GIN{Group: 1, Entry: 2}, KOD: iec103.KODActualValue, Value: iec103.Float32s(2.5)}); err != nil {
		t.Fatal(err)
	}
	if v := core.written("pickup"); v != 2.5 {
		t.Errorf("written %v", v)
	}
	if _, err := c.GenericWrite(ctx, iec103.InfWriteExecute, iec103.DataSet{GIN: iec103.GIN{Group: 1, Entry: 4}, KOD: iec103.KODActualValue, Value: iec103.ASCII("X")}); err == nil {
		t.Error("a read-only entry was written")
	}
	sets, err := c.GenericInterrogation(ctx)
	if err != nil || len(sets) != 2 {
		t.Errorf("generic interrogation: %v %v", sets, err)
	}
	if d, err := c.ReadDirectory(ctx, iec103.GIN{Group: 1, Entry: 4}); err != nil || d.Cause != iec103.CauseGenericReadValid {
		t.Errorf("directory: %+v %v", d, err)
	}
	if h, err := c.ReadHeadings(ctx); err != nil || len(h.Sets) != 1 {
		t.Errorf("headings: %+v %v", h, err)
	}
}

func TestDisturbanceRecording(t *testing.T) {
	cfg := Config{Disturbances: Disturbances{Enabled: true, Trigger: "trip", IntervalMs: 5, Before: 4, After: 6}}
	s, c, _, _ := station(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	time.Sleep(50 * time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "trip", V: true, Q: 192}})
	deadline := time.Now().Add(3 * time.Second)
	for len(s.rec.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	list, err := c.DisturbanceList(ctx, 160)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	d, err := c.Disturbance(ctx, 160, list[0].FAN)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Channels) != 1 || len(d.Channels[0].Values) != 10 || d.Channels[0].Values[0] != 16384 || len(d.Tags) == 0 {
		t.Errorf("record: %d channels, %+v", len(d.Channels), d)
	}
}

// A change while no controlling system is on the line waits for the next one.
func TestChangesWaitForTheNextControllingSystem(t *testing.T) {
	s := New(&fakeCore{writes: map[string]any{}}, t.Logf)
	cfg := Config{Line: iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}, LinkAddress: 1, FunctionType: 160, Points: testMap}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "trip", V: false, Q: 192}})
	s.SetValues([]northbound.Value{{ID: "trip", V: true, Q: 192}}) // no one on the line: held
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { s.serve(a, "test"); close(done) }()
	got := make(chan *iec103.ASDU, 64)
	c, err := client.New(b, client.Config{LinkAddr: 1, NoInitGI: true, NoInitTimeSync: true, PollInterval: 20 * time.Millisecond, Handler: func(x *iec103.ASDU) { got <- x }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(); _ = a.Close(); <-done }()
	wait(t, got, func(x *iec103.ASDU) bool { return x.Cause == iec103.CauseSpontaneous && x.Inf == 68 })
}
