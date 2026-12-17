// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec101server

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/telecontrol"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is core's write path: it takes every write, and keeps them.
type fakeCore struct {
	mu     sync.Mutex
	writes []any
}

func (c *fakeCore) Write(_ context.Context, tagID string, v any, _ string) (iec60870server.WriteResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, v)
	return iec60870server.WriteResult{OK: true, Value: v, Quality: 192}, nil
}

func (c *fakeCore) written() []any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]any(nil), c.writes...)
}

var testMap = []Point{
	{TagID: "run", Path: "Pump/run", DataType: "bool", CommonAddress: 1, IOA: 100, Type: iec60870server.TypeSingle, Writable: true, CommandIOA: 500, TimeTag: true},
	{TagID: "psi", Path: "Pump/psi", DataType: "float", CommonAddress: 1, IOA: 200, Type: iec60870server.TypeFloat},
	{TagID: "count", Path: "Pump/count", DataType: "int", CommonAddress: 1, IOA: 300, Type: iec60870server.TypeTotal},
	{TagID: "sp", Path: "Pump/setpoint", DataType: "int", CommonAddress: 1, IOA: 400, Type: iec60870server.TypeScaled, Writable: true, Select: true},
}

// station starts a server with cfg on one end of a pipe and the library's controlling station on the other.
func station(t *testing.T, cfg Config) (*Server, *client.Client, *fakeCore, chan *asdu.ASDU) {
	t.Helper()
	core := &fakeCore{}
	s := New(core, t.Logf)
	cfg.Line = iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}
	if cfg.Points == nil {
		cfg.Points = testMap
	}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "run", V: true, Q: 192}, {ID: "psi", V: 12.5, Q: 192}, {ID: "count", V: int64(41), Q: 192}, {ID: "sp", V: int64(7), Q: 192}})
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { s.serve(a, "test"); close(done) }()
	p, err := cfg.params()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *asdu.ASDU, 64)
	c, err := client.New(b, client.Config{Params: p, LinkAddr: uint16(cfg.LinkAddress), OwnAddr: uint16(cfg.RemoteAddress),
		PollInterval: 20 * time.Millisecond, Handler: func(x *asdu.ASDU) { got <- x }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = a.Close(); <-done })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	return s, c, core, got
}

func wait(t *testing.T, got chan *asdu.ASDU, want func(*asdu.ASDU) bool) *asdu.ASDU {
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

func TestUnbalancedInterrogationCommandsAndReports(t *testing.T) {
	s, c, core, got := station(t, Config{LinkAddress: 3, LinkAddressSize: 1, TimeTags: "cp24", MeasuredClass2: true})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wait(t, got, func(a *asdu.ASDU) bool { return a.Type == asdu.M_EI_NA_1 })
	res, err := c.Interrogate(ctx, 1, asdu.QOIStation)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[asdu.TypeID]bool{}
	for _, a := range res {
		seen[a.Type] = true
	}
	if !seen[asdu.M_SP_NA_1] || !seen[asdu.M_ME_NC_1] || !seen[asdu.M_ME_NB_1] || seen[asdu.M_IT_NA_1] {
		t.Errorf("station interrogation answered %v", seen)
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 500, Value: false, Qualifier: asdu.QualifierPersistent}); err != nil {
		t.Fatal(err)
	}
	// The read-back is return information with a CP24Time2a time tag (the point has one).
	back := wait(t, got, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseReturnRemote })
	if back.Type != asdu.M_SP_TA_1 {
		t.Errorf("return information as %s, want M_SP_TA_1", back.Type)
	}
	// Selected first: an execution without a selection is refused; with one it is written.
	if err := c.Command(ctx, 1, asdu.SetpointScaled{IOA: 400, Value: 9}); err == nil {
		t.Error("an execution without its selection was taken")
	}
	if err := c.Command(ctx, 1, asdu.SetpointScaled{IOA: 400, Value: 9, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.SetpointScaled{IOA: 400, Value: 9}); err != nil {
		t.Fatal(err)
	}
	if w := core.written(); len(w) != 2 || w[0] != false || w[1] != int64(9) {
		t.Errorf("written %v", w)
	}
	// An address without a command is refused by the authorizer: unknown object address.
	err = c.Command(ctx, 1, asdu.SingleCommand{IOA: 777, Value: true})
	var neg *telecontrol.NegativeError
	if !errors.As(err, &neg) || neg.Cause() != asdu.CauseUnknownIOA {
		t.Errorf("a command to no point: %v", err)
	}
	// A measured value's change goes as class 2, and arrives.
	s.SetValues([]northbound.Value{{ID: "psi", V: 20.5, Q: 192}})
	wait(t, got, func(a *asdu.ASDU) bool { return a.Type == asdu.M_ME_NC_1 && a.Cause == asdu.CauseSpontaneous })
	// Counters on counter interrogation; clock sync, test, delay acquisition answered.
	totals, err := c.CounterInterrogate(ctx, 1, asdu.CounterGeneral, asdu.FreezeRead)
	if err != nil || len(totals) == 0 || totals[0].Type != asdu.M_IT_NA_1 {
		t.Errorf("counter interrogation: %v %v", totals, err)
	}
	if err := c.ClockSync(ctx, 1, time.Now()); err != nil {
		t.Error(err)
	}
	if err := c.TestCommand(ctx, 1); err != nil {
		t.Error(err)
	}
	if _, err := c.MeasureDelay(ctx, 1); err != nil {
		t.Error(err)
	}
	if st := s.Status(); !st.LinkUp || st.Commands != 2 || st.LastClockSync == nil {
		t.Errorf("status %+v", st)
	}
}

func TestBalancedWithTheLargestFields(t *testing.T) {
	m := []Point{{TagID: "run", Path: "Pump/run", DataType: "bool", CommonAddress: 300, IOA: 70000, Type: iec60870server.TypeDouble}}
	_, c, _, got := station(t, Config{LinkMode: "balanced", LinkAddress: 300, RemoteAddress: 7, LinkAddressSize: 2, CauseSize: 2,
		CommonAddressSize: 2, ObjectAddressSize: 3, Points: m})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.Interrogate(ctx, 300, asdu.QOIStation)
	if err != nil || len(res) != 1 || res[0].Type != asdu.M_DP_NA_1 || res[0].First().Address() != 70000 {
		t.Fatalf("interrogation: %v %v", res, err)
	}
	_ = got
}

func TestAddressesMustFitTheFieldSizes(t *testing.T) {
	cfg := Config{Line: iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}, LinkAddress: 1, LinkAddressSize: 1,
		Points: []Point{{TagID: "x", Path: "x", DataType: "bool", CommonAddress: 255, IOA: 1, Type: iec60870server.TypeSingle}}}
	if err := cfg.check(); err == nil {
		t.Error("common address 255 with one octet (the broadcast) was taken")
	}
	cfg.Points[0].CommonAddress, cfg.Points[0].IOA = 1, 70000
	if err := cfg.check(); err == nil {
		t.Error("object address 70000 with two octets was taken")
	}
	cfg.ObjectAddressSize = 3
	if err := cfg.check(); err != nil {
		t.Error(err)
	}
	cfg.LinkAddressSize = 0
	if err := cfg.check(); err == nil {
		t.Error("unbalanced without a link address was taken")
	}
	_ = iec101.DefaultParams
}

// A change while no controlling station is on the line waits for the next one, which gets it once it has reset the
// link (a line carried over TCP comes and goes; the station's events do not).
func TestReportsWaitForTheNextControllingStation(t *testing.T) {
	core := &fakeCore{}
	s := New(core, t.Logf)
	cfg := Config{Line: iec60870server.SerialLine{Line: iec60870.Line{Transport: "listen"}}, LinkAddress: 1, LinkAddressSize: 1, Points: testMap}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "run", V: true, Q: 192}, {ID: "psi", V: 12.5, Q: 192}})
	s.SetValues([]northbound.Value{{ID: "run", V: false, Q: 192}}) // no one on the line: held
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { s.serve(a, "test"); close(done) }()
	p, _ := cfg.params()
	got := make(chan *asdu.ASDU, 16)
	c, err := client.New(b, client.Config{Params: p, LinkAddr: 1, PollInterval: 20 * time.Millisecond, Handler: func(x *asdu.ASDU) { got <- x }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(); _ = a.Close(); <-done }()
	ev := wait(t, got, func(x *asdu.ASDU) bool { return x.Cause == asdu.CauseSpontaneous })
	if ev.Type != asdu.M_SP_TB_1 || ev.First().Address() != 100 {
		t.Errorf("held report %s at %d", ev.Type, ev.First().Address())
	}
}
