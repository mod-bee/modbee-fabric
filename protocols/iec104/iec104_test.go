// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAddressesNamePointsFunctionsAndFiles(t *testing.T) {
	for in, want := range map[string]string{
		"47/11": "47/11", " 47/1.0.11 ": "47/65547", "65534/16777215": "65534/16777215",
		"47/clock-sync": "47/clock-sync", "65535/interrogation": "65535/interrogation", "47/test": "47/test",
		"47/file/1000/3": "47/file/1000/3", "65535/reset-process": "65535/reset-process", "47/switchover": "47/switchover",
	} {
		if got, err := key(in); err != nil || got != want {
			t.Errorf("%q: %q, %v (want %q)", in, got, err, want)
		}
	}
	for _, in := range []string{"47-11", "70000/1", "47/16777216", "47/1.300.1", "47", "65535/11", "65535/test",
		"47/file/0/3", "47/file/1000/0", "47/file/1000/65536", "47/Clock-Sync", "47/clock", "0/interrogation", "65535/switchover"} {
		if _, err := key(in); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
}

func TestAPointsWireTypeAndOptionsAreChecked(t *testing.T) {
	ok := []*pb.Item{
		item(1, "47/11", pb.WireType_JSON), item(2, "47/11", pb.WireType_INT8),
		item(3, "47/12", pb.WireType_BOOL, `{"command":"double","select":"yes","timeTag":"connection","qualifier":3,"commandAddress":2012}`),
		item(4, "47/clock-sync", pb.WireType_DATETIME), item(5, "47/file/1/2", pb.WireType_BYTES), item(6, "47/file/1/2", pb.WireType_STRING),
		item(7, "47/12", pb.WireType_BOOL, `{"command":"","select":"","qualifier":"","commandAddress":null}`),
	}
	for _, it := range ok {
		if _, err := New().Validate(it); err != nil {
			t.Errorf("%s as %s %s: %v", it.GetAddress(), it.GetWireType(), it.GetOptionsJson(), err)
		}
	}
	bad := []*pb.Item{
		item(1, "47/11", pb.WireType_STRING), item(2, "47/file/1/2", pb.WireType_FLOAT32), item(3, "47/test", pb.WireType_JSON),
		item(4, "47/12", pb.WireType_BOOL, `{"command":"pulse"}`), item(5, "47/12", pb.WireType_BOOL, `{"select":"maybe"}`),
		item(6, "47/12", pb.WireType_BOOL, `{"qualifier":200}`), item(7, "47/12", pb.WireType_BOOL, `{"commandAddress":0}`),
	}
	for _, it := range bad {
		if _, err := New().Validate(it); err == nil {
			t.Errorf("%s as %s %s was accepted", it.GetAddress(), it.GetWireType(), it.GetOptionsJson())
		}
	}
}

func TestEveryMonitoredTypeReads(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	for _, x := range []struct {
		address string
		w       pb.WireType
		want    any
	}{
		{"47/11", pb.WireType_FLOAT32, 20.5}, {"47/12", pb.WireType_BOOL, true}, {"47/13", pb.WireType_UINT8, uint64(2)},
		{"47/13", pb.WireType_BOOL, true}, {"47/14", pb.WireType_INT8, int64(-5)}, {"47/15", pb.WireType_UINT32, uint64(0xDEADBEEF)},
		{"47/16", pb.WireType_FLOAT32, 0.5}, {"47/17", pb.WireType_INT16, int64(-1234)}, {"47/18", pb.WireType_UINT16, uint64(0xF0)},
		{"47/20", pb.WireType_BOOL, true}, {"47/21", pb.WireType_UINT8, uint64(5)}, {"47/22", pb.WireType_UINT8, uint64(8)},
		{"47/23", pb.WireType_FLOAT64, -0.25},
	} {
		v := readOne(t, c, item(1, x.address, x.w))
		got, _ := drv.FromValue(v)
		if v.GetQuality() != drv.QualityGood || got != x.want {
			t.Errorf("%s as %s: %v (quality %d), want %v", x.address, x.w, got, v.GetQuality(), x.want)
		}
	}
	if v := readOne(t, c, item(1, "47/19", pb.WireType_BOOL)); v.GetSourceTsMs() != stationTime.UnixMilli() {
		t.Errorf("a time-tagged point is stamped %d, not the station's %d", v.GetSourceTsMs(), stationTime.UnixMilli())
	}
	var ev map[string]any
	_ = json.Unmarshal([]byte(readOne(t, c, item(1, "47/21", pb.WireType_JSON)).GetJson()), &ev)
	if ev["general"] != true || ev["l2"] != true || ev["l1"] != false || ev["durationMs"] != float64(40) {
		t.Errorf("protection start as JSON: %v", ev)
	}
	_ = json.Unmarshal([]byte(readOne(t, c, item(1, "47/14", pb.WireType_JSON)).GetJson()), &ev)
	if ev["transient"] != true || ev["value"] != float64(-5) {
		t.Errorf("step position as JSON: %v", ev)
	}
}

// A point the interrogation leaves out is asked for with a read command; one the station does not have is bad.
func TestAReadCommandAsksForAnUnreportedPoint(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	start := time.Now()
	if v := readOne(t, c, item(1, "47/50", pb.WireType_INT16)); v.GetI() != 77 || v.GetQuality() != drv.QualityGood {
		t.Fatalf("47/50 by read command: %v", v)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("the read command's answer took %v", time.Since(start))
	}
	if v := readOne(t, c, item(1, "47/51", pb.WireType_INT16)); v.GetQuality() != drv.QualityBad {
		t.Fatalf("an unknown point read as %v", v)
	}
}

func TestWritesAreCommands(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	cases := []struct {
		it    *pb.Item
		v     *pb.Value
		typ   asdu.TypeID
		after any
	}{
		{item(1, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}}, asdu.C_SC_NA_1, false},
		{item(2, "47/13", pb.WireType_UINT8), &pb.Value{V: &pb.Value_U{U: 1}}, asdu.C_DC_NA_1, uint64(1)},
		{item(3, "47/11", pb.WireType_FLOAT32), &pb.Value{V: &pb.Value_D{D: 42.25}}, asdu.C_SE_NC_1, 42.25},
		{item(4, "47/17", pb.WireType_INT16, `{"timeTag":"yes"}`), &pb.Value{V: &pb.Value_I{I: 321}}, asdu.C_SE_TB_1, int64(321)},
		{item(5, "47/16", pb.WireType_FLOAT32), &pb.Value{V: &pb.Value_D{D: -0.5}}, asdu.C_SE_NA_1, -0.5},
		{item(6, "47/15", pb.WireType_UINT32), &pb.Value{V: &pb.Value_U{U: 0x0F0F}}, asdu.C_BO_NA_1, uint64(0x0F0F)},
		{item(7, "47/14", pb.WireType_INT8), &pb.Value{V: &pb.Value_I{I: 2}}, asdu.C_RC_NA_1, nil},
		{item(8, "47/30", pb.WireType_FLOAT32, `{"command":"setpoint-float","commandAddress":31}`), &pb.Value{V: &pb.Value_D{D: 7.5}}, asdu.C_SE_NC_1, 7.5},
	}
	for _, x := range cases {
		if s := writeOne(c, x.it, x.v); !s.GetOk() {
			t.Fatalf("%s: %s", x.it.GetAddress(), s.GetError())
		}
		got := st.received()
		if last := got[len(got)-1]; last.Type != x.typ {
			t.Errorf("%s was sent as %s, want %s", x.it.GetAddress(), last.Type, x.typ)
		}
		if x.after != nil {
			if v, _ := drv.FromValue(readOne(t, c, x.it)); v != x.after {
				t.Errorf("%s read back %v, want %v", x.it.GetAddress(), v, x.after)
			}
		}
	}
	if s := writeOne(c, item(9, "47/99", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: true}}); s.GetOk() || !strings.Contains(s.GetError(), "refused") {
		t.Fatalf("a refused command: %v", s)
	}
	if s := writeOne(c, item(10, "47/13", pb.WireType_UINT8), &pb.Value{V: &pb.Value_U{U: 3}}); s.GetOk() {
		t.Fatal("a double command of 3 was sent")
	}
}

// Parameters of a measured value are loaded in the point's format, and activated; the station confirms each.
func TestParametersAreLoadedAndActivated(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	for _, x := range []struct {
		it  *pb.Item
		v   *pb.Value
		typ asdu.TypeID
	}{
		{item(1, "47/11", pb.WireType_FLOAT32, `{"command":"parameter-threshold"}`), &pb.Value{V: &pb.Value_D{D: 0.5}}, asdu.P_ME_NC_1},
		{item(2, "47/16", pb.WireType_FLOAT32, `{"command":"parameter-smoothing"}`), &pb.Value{V: &pb.Value_D{D: 0.25}}, asdu.P_ME_NA_1},
		{item(3, "47/17", pb.WireType_INT16, `{"command":"parameter-low-limit"}`), &pb.Value{V: &pb.Value_I{I: -100}}, asdu.P_ME_NB_1},
		{item(4, "47/11", pb.WireType_FLOAT32, `{"command":"parameter-activation"}`), &pb.Value{V: &pb.Value_I{I: 3}}, asdu.P_AC_NA_1},
	} {
		if s := writeOne(c, x.it, x.v); !s.GetOk() {
			t.Fatalf("%s %s: %s", x.it.GetAddress(), x.it.GetOptionsJson(), s.GetError())
		}
		got := st.received()
		if last := got[len(got)-1]; last.Type != x.typ || last.Cause != asdu.CauseActivation {
			t.Errorf("%s was sent as %s (%s), want %s", x.it.GetAddress(), last.Type, last.Cause, x.typ)
		}
	}
	got := st.received()
	if p := got[0].Objects[0].(asdu.ParameterFloat); p.Value != 0.5 || p.Qualifier != asdu.ParameterThreshold {
		t.Errorf("threshold: %+v", p)
	}
	if p := got[2].Objects[0].(asdu.ParameterScaled); p.Value != -100 || p.Qualifier != asdu.ParameterLowLimit {
		t.Errorf("low limit: %+v", p)
	}
	if p := got[3].Objects[0].(asdu.ParameterActivation); p.Qualifier != asdu.ActivateCyclic {
		t.Errorf("activation: %+v", p)
	}
	for _, x := range []struct {
		it *pb.Item
		v  *pb.Value
	}{
		{item(5, "47/16", pb.WireType_FLOAT32, `{"command":"parameter-high-limit"}`), &pb.Value{V: &pb.Value_D{D: 2}}},
		{item(6, "47/12", pb.WireType_BOOL, `{"command":"parameter-threshold"}`), &pb.Value{V: &pb.Value_B{B: true}}},
		{item(7, "47/11", pb.WireType_FLOAT32, `{"command":"parameter-activation"}`), &pb.Value{V: &pb.Value_I{I: 4}}},
	} {
		if s := writeOne(c, x.it, x.v); s.GetOk() {
			t.Errorf("%s %s was sent", x.it.GetAddress(), x.it.GetOptionsJson())
		}
	}
}

func TestSelectBeforeOperateAndQualifiers(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), map[string]any{"control": "select-execute", "commandTime": true})
	if s := writeOne(c, item(1, "47/13", pb.WireType_BOOL, `{"qualifier":2}`), &pb.Value{V: &pb.Value_B{B: false}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	got := st.received()
	if len(got) != 2 {
		t.Fatalf("%d commands, want a select and an execute", len(got))
	}
	sel, exe := got[0].Objects[0].(asdu.DoubleCommand), got[1].Objects[0].(asdu.DoubleCommand)
	if !sel.Select || exe.Select || got[0].Type != asdu.C_DC_TA_1 || exe.Value != asdu.DoubleOff || exe.Qualifier != asdu.QualifierLongPulse {
		t.Fatalf("select %+v (%s), execute %+v", sel, got[0].Type, exe)
	}
	if exe.Time.Time.IsZero() || time.Since(exe.Time.Time) > 5*time.Second {
		t.Fatalf("the time tag is %v", exe.Time.Time)
	}
	// A point can ask for direct execution against the connection's select before operate.
	if s := writeOne(c, item(2, "47/12", pb.WireType_BOOL, `{"select":"no","timeTag":"no"}`), &pb.Value{V: &pb.Value_B{B: true}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	if got := st.received(); len(got) != 3 || got[2].Type != asdu.C_SC_NA_1 {
		t.Fatalf("direct single command: %d commands, last %s", len(got), got[len(got)-1].Type)
	}
}

func TestStationFunctions(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	at := item(1, "47/clock-sync", pb.WireType_DATETIME)
	if s := writeOne(c, at, &pb.Value{V: &pb.Value_I{I: stationTime.UnixMilli()}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	st.mu.Lock()
	clock := st.clock
	st.mu.Unlock()
	if !clock.Equal(stationTime) {
		t.Fatalf("the station's clock was set to %v", clock)
	}
	if v := readOne(t, c, at); v.GetQuality() != drv.QualityGood || time.Since(time.UnixMilli(v.GetI())) > 5*time.Second {
		t.Fatalf("clock-sync reads as %v", v)
	}
	for _, x := range []struct {
		address string
		v       *pb.Value
	}{
		{"47/test", &pb.Value{V: &pb.Value_B{B: true}}}, {"47/reset-process", &pb.Value{V: &pb.Value_I{I: 2}}},
		{"47/interrogation", &pb.Value{V: &pb.Value_I{I: 0}}}, {"47/counter-interrogation", &pb.Value{V: &pb.Value_I{I: 1}}},
	} {
		if s := writeOne(c, item(2, x.address, pb.WireType_INT64), x.v); !s.GetOk() {
			t.Fatalf("%s: %s", x.address, s.GetError())
		}
	}
	st.mu.Lock()
	tests, resets, frozen := st.tests, st.resets, st.frozen
	st.mu.Unlock()
	if tests != 1 || len(resets) != 1 || resets[0] != asdu.ResetPendingEvents || frozen != 1 {
		t.Fatalf("tests %d, resets %v, freezes %d", tests, resets, frozen)
	}
	// The freeze is followed by a read of the frozen totals, which arrive after the command is confirmed.
	total := item(3, "47/40", pb.WireType_INT32)
	v := readOne(t, c, total)
	for end := time.Now().Add(5 * time.Second); v.GetI() != 1001 && time.Now().Before(end); v = readOne(t, c, total) {
		time.Sleep(10 * time.Millisecond)
	}
	if v.GetI() != 1001 {
		t.Fatalf("the frozen counter: %v", v)
	}
	if s := writeOne(c, item(4, "47/reset-process", pb.WireType_INT64), &pb.Value{V: &pb.Value_I{I: 3}}); s.GetOk() {
		t.Fatal("a reset of 3 was sent")
	}
}

// The connection's settings reach the wire: the originator address of its requests, the time zone of the station's
// time tags.
func TestTheOriginatorAndTheTimeZoneAreTheConnections(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), map[string]any{"originator": 9, "timeZone": "Europe/Berlin"})
	if s := writeOne(c, item(1, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	if got := st.received(); got[0].Originator != 9 {
		t.Errorf("the command's originator is %d", got[0].Originator)
	}
	// 05:06:07 on the wire is Berlin's time (UTC+1 in March): 04:06:07 UTC.
	if v := readOne(t, c, item(2, "47/19", pb.WireType_BOOL)); v.GetSourceTsMs() != stationTime.Add(-time.Hour).UnixMilli() {
		t.Errorf("a Berlin time tag is stamped %v", time.UnixMilli(v.GetSourceTsMs()).UTC())
	}
	for _, bad := range []map[string]any{{"originator": 256}, {"timeZone": "Mars/Olympus"}, {"control": "maybe"}, {"counterFreeze": "melt"},
		{"clockSync": "always"}, {"counterGroup": 5}, {"backupHosts": "10.0.0.1:99999"}, {"tls": true, "caPem": "no"}, {"secure": true}} {
		cfg := map[string]any{"host": "127.0.0.1", "port": st.port()}
		for k, v := range bad {
			cfg[k] = v
		}
		raw, _ := json.Marshal(cfg)
		if c, err := New().Dial(context.Background(), string(raw)); err == nil {
			_ = c.Close()
			t.Errorf("%v was dialled", bad)
		}
	}
	if p := (Config{K: 5, W: 3, T0S: 7, T1S: 9, T2S: 4, TestAfterS: 11}).params(); p.K != 5 || p.W != 3 || p.T0 != 7*time.Second ||
		p.T1 != 9*time.Second || p.T2 != 4*time.Second || p.T3 != 11*time.Second {
		t.Errorf("link parameters %+v", p)
	}
}

func TestCountersAndClockFollowTheConnection(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), map[string]any{"counterS": 3600, "counterFreeze": "freeze", "clockSync": "connect"})
	eventually(t, "the station's clock set", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return time.Since(st.clock) < 5*time.Second
	})
	eventually(t, "the counters frozen and read", func() bool {
		v := readOne(t, c, item(1, "47/40", pb.WireType_JSON))
		var m map[string]any
		_ = json.Unmarshal([]byte(v.GetJson()), &m)
		return m["value"] == float64(1001) && m["sequence"] == float64(3) && m["adjusted"] == true
	})
}

func TestFilesAreReadWrittenAndBrowsed(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	if v := readOne(t, c, item(1, "47/file/1000/3", pb.WireType_STRING)); v.GetS() != "disturbance record" {
		t.Fatalf("the file: %v", v)
	}
	if s := writeOne(c, item(2, "47/file/1001/4", pb.WireType_BYTES), &pb.Value{V: &pb.Value_Raw{Raw: []byte("settings v2")}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	st.mu.Lock()
	up := string(st.files[[2]uint32{1001, 4}])
	st.mu.Unlock()
	if up != "settings v2" {
		t.Fatalf("the station received %q", up)
	}
	var files []string
	err := c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{From: "47/file"}, func(n *pb.BrowseNode) error {
		files = append(files, n.GetAddress())
		return nil
	})
	if err != nil || len(files) != 2 {
		t.Fatalf("the directory: %v %v", files, err)
	}
}

func TestBrowseListsStationsPointsAndFunctions(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	nodes := map[string]*pb.BrowseNode{}
	err := c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{Depth: 2}, func(n *pb.BrowseNode) error {
		nodes[n.GetAddress()] = n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for addr, w := range map[string]pb.WireType{"47/11": pb.WireType_FLOAT32, "47/12": pb.WireType_BOOL, "47/13": pb.WireType_UINT8,
		"47/40": pb.WireType_INT32, "47/20": pb.WireType_JSON, "47/clock-sync": pb.WireType_INT64} {
		if n := nodes[addr]; n == nil || n.GetWireType() != w {
			t.Errorf("%s: %v", addr, n)
		}
	}
	if n := nodes["47"]; n == nil || !n.GetHasChildren() {
		t.Errorf("the station: %v", n)
	}
	// A point is writable when a command answers its type: a measured value's set point, not a total or an event.
	for addr, w := range map[string]bool{"47/11": true, "47/12": true, "47/40": false, "47/20": false} {
		if n := nodes[addr]; n == nil || n.GetWritable() != w {
			t.Errorf("%s writable: %v", addr, n)
		}
	}
}

// A station's end of initialisation is followed by a general interrogation of it.
func TestAStationThatRestartsIsInterrogatedAgain(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	before := readOne(t, c, item(1, "47/interrogation", pb.WireType_INT64)).GetI()
	time.Sleep(5 * time.Millisecond)
	if _, err := st.srv.Broadcast(context.Background(), asdu.New(asdu.CauseInitialized, 47, asdu.EndOfInitialization{})); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new interrogation", func() bool { return readOne(t, c, item(1, "47/interrogation", pb.WireType_INT64)).GetI() > before })
}

func TestSubscriptionsPassReportsOn(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	got := make(chan *pb.Value, 16)
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "47/12", pb.WireType_BOOL)}, 0, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	<-got
	_ = writeOne(c, item(2, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}})
	for v := range got {
		if !v.GetB() {
			return
		}
	}
}

func TestALostStationFailsTheConnection(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	_ = st.srv.Close()
	select {
	case err := <-c.(drv.Watcher).Failed():
		if err == nil {
			t.Fatal("failed without a reason")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the closed station was not noticed")
	}
}

// A counter point has its total from the start: with no periodic counter interrogation set, the totals are read once
// on connecting (nothing frozen), as a station answers no read command for them.
func TestCountersAreReadOnConnecting(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	if v := readOne(t, c, item(1, "47/40", pb.WireType_INT32)); v.GetI() != 1000 || v.GetQuality() != drv.QualityGood {
		t.Fatalf("the total: %v", v)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.frozen != 0 {
		t.Fatal("a counter was frozen")
	}
}
