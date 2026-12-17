// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/link"
)

// fakeCore is core's write path: it records every write and refuses the tags it is told to.
type fakeCore struct {
	mu       sync.Mutex
	writes   []string
	refuse   map[string]app.CommandStatus
	readBack map[string]any
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, who string) (*northbound.Value, app.CommandStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, fmt.Sprintf("%s=%v by %s", tagID, v, who))
	if st, ok := f.refuse[tagID]; ok {
		return nil, st, errors.New("refused")
	}
	if b, ok := f.readBack[tagID]; ok {
		return &northbound.Value{ID: tagID, V: b, Q: qualityGood}, 0, nil
	}
	return &northbound.Value{ID: tagID, V: v, Q: qualityGood}, 0, nil
}

func (f *fakeCore) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

func at(n int) *int { return &n }

// baseConfig maps one point of each type on outstation 10, a second outstation (11) with one analog input.
func baseConfig() Config {
	return Config{
		Version: 1, Transport: "tcp", Address: 10, EventLimit: 100,
		Identity: Identity{Name: "gw-test", Version: "1.2.3"},
		Points: []Point{
			{TagID: "run", Path: "Pump/run", DataType: "bool", Type: "binary-input", Index: 0, Class: 1, StaticVariation: 2, EventVariation: 2},
			{TagID: "valve", Path: "Pump/valve", DataType: "int", Type: "double-bit", Index: 0, Class: 1, StaticVariation: 2, EventVariation: 2},
			{TagID: "start", Path: "Pump/start", DataType: "bool", Type: "binary-output", Index: 0, Class: 1, StaticVariation: 2, EventVariation: 2, Writable: true},
			{TagID: "locked", Path: "Pump/locked", DataType: "bool", Type: "binary-output", Index: 1, Class: 1, StaticVariation: 2, EventVariation: 2},
			{TagID: "strokes", Path: "Pump/strokes", DataType: "int", Type: "counter", Index: 0, Class: 2, StaticVariation: 1, EventVariation: 5, Frozen: true},
			{TagID: "psi", Path: "Pump/psi", DataType: "float", Type: "analog-input", Index: 0, Class: 1, StaticVariation: 5, EventVariation: 7, Deadband: 0.5},
			{TagID: "speed", Path: "Pump/speed", DataType: "int", Type: "analog-output", Index: 0, Class: 1, StaticVariation: 1, EventVariation: 3, Writable: true},
			{TagID: "label", Path: "Pump/label", DataType: "string", Type: "octet-string", Index: 0, Class: 3, Writable: true},
			{TagID: "note", Path: "Pump/note", DataType: "string", Type: "octet-string", Index: 1, Class: 3},
			{TagID: "flow", Path: "Line/flow", DataType: "float", Type: "analog-input", Index: 0, Station: at(11), Class: 1, StaticVariation: 5, EventVariation: 7},
		},
	}
}

func startServer(t *testing.T, cfg Config, core *fakeCore) *Server {
	t.Helper()
	s := New(core, 0, t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.SetValues([]northbound.Value{
		{ID: "run", V: true, Q: 192}, {ID: "valve", V: 2.0, Q: 192}, {ID: "start", V: false, Q: 192}, {ID: "locked", V: true, Q: 522},
		{ID: "strokes", V: 41.0, Q: 192}, {ID: "psi", V: 12.5, Q: 192}, {ID: "speed", V: 900.0, Q: 192},
		{ID: "label", V: "P-101", Q: 192}, {ID: "note", V: "duty", Q: 257}, {ID: "flow", V: 3.25, Q: 192},
	})
	return s
}

func dialMaster(t *testing.T, s *Server, outstation link.Address, opts ...client.Option) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// No automatic polls (events, integrity on a restart): each test reads what it checks itself.
	opts = append([]client.Option{client.WithAddresses(1, outstation), client.WithStartup(client.Startup{}), client.WithResponseTimeout(3 * time.Second),
		client.WithAutoEventPoll(false), client.WithAutoIntegrity(false)}, opts...)
	c, err := client.Dial(ctx, fmt.Sprintf("127.0.0.1:%d", s.Port()), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func byKey(ms []client.Measurement) map[string]app.Value {
	out := map[string]app.Value{}
	for _, m := range ms {
		ev := ""
		if m.Event {
			ev = "e"
		}
		out[fmt.Sprintf("%sg%d/%d", ev, m.GV.Group(), m.Index)] = m.Value
	}
	return out
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestIntegrityPollServesTheMapWithQualityAsFlags(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	m := dialMaster(t, s, 10)
	r, err := m.IntegrityPoll(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	got := byKey(r.Measurements())
	if v := got["g1/0"].(app.Binary); !v.Value || v.Flags != app.FlagOnline {
		t.Errorf("binary input %+v", v)
	}
	if v := got["g3/0"].(app.DoubleBitBinary); v.Value != app.DoubleBitOn {
		t.Errorf("double-bit %+v", v)
	}
	if v := got["g10/1"].(app.Binary); !v.Value || v.Flags&app.FlagOnline != 0 || v.Flags&app.FlagCommLost == 0 {
		t.Errorf("a not-connected output must read COMM_LOST, not ONLINE: %+v", v)
	}
	if v := got["g20/0"].(app.Counter); v.Value != 41 {
		t.Errorf("counter %+v", v)
	}
	if v := got["g21/0"].(app.Counter); v.Flags&app.FlagRestart == 0 {
		t.Errorf("an unfrozen frozen counter reads RESTART: %+v", v)
	}
	if v := got["g30/0"].(app.Analog); v.Value != 12.5 || v.Flags != app.FlagOnline {
		t.Errorf("analog input %+v", v)
	}
	if v := got["g40/0"].(app.Analog); v.Value != 900 {
		t.Errorf("analog output %+v", v)
	}
	if v := got["g110/0"].(app.OctetString); string(v.Data) != "P-101" {
		t.Errorf("octet string %+v", v)
	}
	if _, ok := got["g30/1"]; ok {
		t.Errorf("outstation 11's point is served by outstation 10")
	}
	// The second outstation on the same port.
	r, err = dialMaster(t, s, 11).IntegrityPoll(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := byKey(r.Measurements())["g30/0"].(app.Analog); !ok || v.Value != 3.25 {
		t.Errorf("outstation 11: %+v", r.Measurements())
	}
}

func TestChangesAreEventsByClassAndDeadband(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	m := dialMaster(t, s, 10)
	if _, err := m.IntegrityPoll(ctx(t)); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s.SetValues([]northbound.Value{
		{ID: "psi", V: 12.7, Q: 192, T: at.UnixMilli()}, // within the deadband: no event
		{ID: "run", V: false, Q: 192, T: at.UnixMilli()},
		{ID: "strokes", V: 42.0, Q: 192},
	})
	r, err := m.EventPoll(ctx(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	got := byKey(r.Measurements())
	if _, ok := got["eg32/0"]; ok {
		t.Errorf("a change within the deadband made an event")
	}
	ev, ok := got["eg2/0"].(app.Binary)
	if !ok || ev.Value {
		t.Fatalf("binary input event: %+v", r.Measurements())
	}
	if d := ev.Time.Time().Sub(at); d < -time.Second || d > time.Second {
		t.Errorf("the event's time is %v, the read was at %v", ev.Time.Time(), at)
	}
	if _, ok := got["eg22/0"]; ok {
		t.Errorf("a class 2 event in a class 1 poll")
	}
	s.SetValues([]northbound.Value{{ID: "psi", V: 14.0, Q: 192}})
	r, err = m.EventPoll(ctx(t), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	got = byKey(r.Measurements())
	if v, ok := got["eg32/0"].(app.Analog); !ok || v.Value != 14 {
		t.Errorf("analog event past the deadband: %+v", r.Measurements())
	}
	if v, ok := got["eg22/0"].(app.Counter); !ok || v.Value != 42 {
		t.Errorf("counter event: %+v", r.Measurements())
	}
}

func TestControlsGoThroughCoresWritePath(t *testing.T) {
	core := &fakeCore{refuse: map[string]app.CommandStatus{}, readBack: map[string]any{"speed": 1200.0}}
	s := startServer(t, baseConfig(), core)
	m := dialMaster(t, s, 10)
	st, err := m.Operate(ctx(t), client.SelectBeforeOperate, client.CROB(0, app.OpLatchOn, 0, 0))
	if err != nil || st[0] != app.StatusSuccess {
		t.Fatalf("latch on: %v %v", st, err)
	}
	if w := core.taken(); len(w) != 1 || w[0] != "start=true by 1" {
		t.Fatalf("writes %v", w)
	}
	r, _ := m.Read(ctx(t), app.IndexRange(app.GV(10, 0), 0, 0))
	if v := byKey(r.Measurements())["g10/0"].(app.Binary); !v.Value {
		t.Errorf("the output's status after the command: %+v", v)
	}
	// A trip of a trip/close pair is false.
	st, _ = m.Operate(ctx(t), client.DirectOperate, client.Command{Index: 0, Value: app.CROB{Op: app.OpPulseOn, TripClose: app.TCCTrip, Count: 1, OnTime: 100}})
	if st[0] != app.StatusSuccess || core.taken()[0] != "start=false by 1" {
		t.Errorf("trip: %v", st)
	}
	// A set-point: an int tag takes it rounded; its status is the read-back.
	st, _ = m.Operate(ctx(t), client.DirectOperate, client.Command{Index: 0, Value: app.AnalogOutput{Value: 1199.6}, GV: app.G41V3})
	if st[0] != app.StatusSuccess || core.taken()[0] != "speed=1200 by 1" {
		t.Errorf("set-point: %v", st)
	}
	r, _ = m.Read(ctx(t), app.IndexRange(app.GV(40, 0), 0, 0))
	if v := byKey(r.Measurements())["g40/0"].(app.Analog); v.Value != 1200 {
		t.Errorf("set-point status %+v", v)
	}
	// Not writable, or not mapped: NOT_SUPPORTED, and core never sees it.
	st, _ = m.Operate(ctx(t), client.DirectOperate, client.CROB(1, app.OpLatchOn, 0, 0))
	st2, _ := m.Operate(ctx(t), client.DirectOperate, client.CROB(7, app.OpLatchOn, 0, 0))
	if st[0] != app.StatusNotSupported || st2[0] != app.StatusNotSupported || len(core.taken()) != 0 {
		t.Errorf("refused controls: %v %v", st, st2)
	}
	// Core refuses: the master gets core's status.
	core.refuse["start"] = app.StatusDownstreamFail
	st, _ = m.Operate(ctx(t), client.DirectOperate, client.CROB(0, app.OpLatchOff, 0, 0))
	if st[0] != app.StatusDownstreamFail {
		t.Errorf("core's refusal: %v", st)
	}
	if v := s.Status(); v.Commands < 4 || v.Refused < 1 || len(v.Masters) != 1 || v.RequestsPerMinute == 0 {
		t.Errorf("status %+v", v)
	}
}

func TestOctetStringWrites(t *testing.T) {
	core := &fakeCore{}
	s := startServer(t, baseConfig(), core)
	m := dialMaster(t, s, 10)
	h := app.Header{GV: app.GV(110, 5), Objects: []app.Object{{Index: 0, Value: app.OctetString{Data: []byte("P-202")}}}}
	h.Qualifier = app.Qualifier(0x28)
	if r, err := m.Write(ctx(t), h); err != nil || r.IIN&app.IINParameterError != 0 {
		t.Fatalf("write: %v %v", r, err)
	}
	if w := core.taken(); len(w) != 1 || w[0] != "label=P-202 by of outstation 10" {
		t.Fatalf("writes %v", w)
	}
	// A string the map does not let masters write: refused (IIN2.2), core never sees it, the point keeps its value.
	h.Objects[0].Index = 1
	r, err := m.Write(ctx(t), h)
	if err == nil && r.IIN&app.IINParameterError == 0 {
		t.Errorf("an unwritable octet string was written")
	}
	if len(core.taken()) != 0 {
		t.Errorf("core saw a refused write")
	}
	res, _ := m.Read(ctx(t), app.IndexRange(app.GV(110, 0), 1, 1))
	if v := byKey(res.Measurements())["g110/1"].(app.OctetString); string(v.Data) != "duty" {
		t.Errorf("a refused write changed the point: %q", v.Data)
	}
}

func TestUnsolicitedTimeSyncFreezeAndAttributes(t *testing.T) {
	cfg := baseConfig()
	cfg.Unsolicited = Unsolicited{Enabled: true, Retries: 3}
	cfg.TimeSyncMinutes = 60
	s := startServer(t, cfg, &fakeCore{})
	got := make(chan client.Measurement, 16)
	m := dialMaster(t, s, 10, client.WithHandler(client.HandlerFunc(func(info client.ResponseInfo, ms []client.Measurement) {
		if info.Unsolicited {
			for _, x := range ms {
				got <- x
			}
		}
	})), client.WithStartup(client.Startup{EnableUnsolicited: []int{1, 2, 3}}))
	s.SetValues([]northbound.Value{{ID: "run", V: false, Q: 192}})
	select {
	case x := <-got:
		if x.GV.Group() != 2 || x.Value.(app.Binary).Value {
			t.Errorf("unsolicited %+v", x)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no unsolicited event")
	}
	if err := m.SyncTime(ctx(t), client.TimeSyncLAN); err != nil {
		t.Fatal(err)
	}
	if s.Status().LastTimeSync == nil {
		t.Errorf("the time synchronization is not in the status")
	}
	if err := m.Freeze(ctx(t), false, false, app.AllObjects(app.GV(20, 0))); err != nil {
		t.Fatal(err)
	}
	r, _ := m.Read(ctx(t), app.IndexRange(app.GV(21, 0), 0, 0))
	if v := byKey(r.Measurements())["g21/0"].(app.Counter); v.Value != 41 {
		t.Errorf("frozen counter %+v", v)
	}
	attrs, err := m.ReadAttributes(ctx(t), 254)
	if err != nil {
		t.Fatal(err)
	}
	if attrs[247].Text() != "gw-test" || attrs[242].Text() != "1.2.3" || attrs[252].Text() != "ModBee" {
		t.Errorf("attributes %v", attrs)
	}
	if err := m.WriteAttribute(ctx(t), 247, app.StringAttribute("renamed")); err == nil {
		t.Errorf("a master renamed the gateway")
	}
}

func TestConfigChangesWithoutARestart(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	m := dialMaster(t, s, 10)
	cfg := baseConfig()
	cfg.Version = 2
	cfg.Points = append(cfg.Points, Point{TagID: "temp", Path: "Pump/temp", DataType: "float", Type: "analog-input", Index: 5, Class: 1, StaticVariation: 5, EventVariation: 7})
	cfg.Points[0].Index = 3 // the binary input moves
	s.SetValues([]northbound.Value{{ID: "temp", V: 61.5, Q: 192}})
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	r, err := m.IntegrityPoll(ctx(t)) // the same connection: points changed in place
	if err != nil {
		t.Fatal(err)
	}
	got := byKey(r.Measurements())
	if v, ok := got["g30/5"].(app.Analog); !ok || v.Value != 61.5 {
		t.Errorf("the new point: %+v", r.Measurements())
	}
	if _, ok := got["g1/0"]; ok {
		t.Errorf("the moved point is still at 0")
	}
	if _, ok := got["g1/3"]; !ok {
		t.Errorf("the moved point is not at 3")
	}
	// A new outstation address serves anew.
	cfg.Version, cfg.Address = 3, 20
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := dialMaster(t, s, 20).IntegrityPoll(ctx(t)); err != nil {
		t.Errorf("outstation 20: %v", err)
	}
	if !strings.Contains(s.describe(), "[20 11]") {
		t.Errorf("describe: %s", s.describe())
	}
}

func TestMastersAndAllowlist(t *testing.T) {
	cfg := baseConfig()
	cfg.Masters = []int{1}
	cfg.Allow = []string{"10.99.0.0/16"}
	s := startServer(t, cfg, &fakeCore{})
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := client.Dial(cctx, fmt.Sprintf("127.0.0.1:%d", s.Port()), client.WithAddresses(1, 10), client.WithStartup(client.Startup{Integrity: true}), client.WithResponseTimeout(time.Second))
	if err == nil {
		_ = c.Close()
		t.Fatal("a master from outside the allowlist was answered")
	}
	cfg.Version, cfg.Allow = 2, []string{"127.0.0.1"}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := dialMaster(t, s, 10).IntegrityPoll(ctx(t)); err != nil {
		t.Errorf("master 1 from the allowlist: %v", err)
	}
	cctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if c, err := client.Dial(cctx2, fmt.Sprintf("127.0.0.1:%d", s.Port()), client.WithAddresses(2, 10), client.WithStartup(client.Startup{Integrity: true}), client.WithResponseTimeout(time.Second)); err == nil {
		_ = c.Close()
		t.Error("master 2 was answered; only master 1 is")
	}
}

func TestLinkDownMarksEveryPointCommLost(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	s.LinkUp(false)
	r, err := dialMaster(t, s, 10).IntegrityPoll(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if v := byKey(r.Measurements())["g30/0"].(app.Analog); v.Flags&app.FlagOnline != 0 || v.Flags&app.FlagCommLost == 0 || v.Value != 12.5 {
		t.Errorf("with core gone: %+v", v)
	}
}

// TestCommandEvents: with a command event class, each command of an output is reported as an event (g13).
func TestCommandEvents(t *testing.T) {
	cfg := baseConfig()
	cfg.CommandEventClass, cfg.SelfAddress = 2, true
	s := startServer(t, cfg, &fakeCore{})
	m := dialMaster(t, s, 10)
	if st, err := m.Operate(ctx(t), client.DirectOperate, client.CROB(0, app.OpLatchOn, 0, 0)); err != nil || st[0] != app.StatusSuccess {
		t.Fatalf("operate: %v %v", st, err)
	}
	r, err := m.EventPoll(ctx(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byKey(r.Measurements())["eg13/0"]; !ok {
		t.Errorf("no command event (g13) in class 2: %+v", r.Measurements())
	}
}

// The limits on the card are the outstation's: one control per request answers a second with TOO_MANY_OBJS, and a
// combination the library refuses is not taken.
func TestLimits(t *testing.T) {
	cfg := baseConfig()
	cfg.Limits = Limits{MaxControls: 1, SelectTimeoutMs: 2000, ConfirmTimeoutMs: 3000, MaxConnections: 4, MaxConnectionsPerSource: 2, MaxFragmentTx: 1024}
	core := &fakeCore{refuse: map[string]app.CommandStatus{}, readBack: map[string]any{}}
	s := startServer(t, cfg, core)
	m := dialMaster(t, s, 10)
	st, err := m.Operate(ctx(t), client.DirectOperate, client.CROB(0, app.OpLatchOn, 0, 0), client.CROB(0, app.OpLatchOff, 0, 0))
	if len(st) != 2 || st[1] != app.StatusTooManyObjects {
		t.Fatalf("two controls with a limit of one: %v %v", st, err)
	}
	bad := baseConfig()
	bad.Limits = Limits{MaxConnections: 2, MaxConnectionsPerSource: 3}
	if err := New(core, 0, t.Logf).SetConfig(bad); err == nil {
		t.Fatal("more connections per source than in all was taken")
	}
}
