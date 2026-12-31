// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is core's write path as the server sees it: what was written, by whom; a refusal for one tag.
type fakeCore struct {
	mu     sync.Mutex
	writes []string
	refuse map[string]bool
	// noReadBack: a write is only taken (as the PLC's: it reaches the program at its next run), not read back
	noReadBack bool
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, client string) (WriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse[tagID] {
		return WriteResult{Error: "the device refused it"}, nil
	}
	f.writes = append(f.writes, fmt.Sprintf("%s=%v by %s", tagID, v, client))
	if f.noReadBack {
		return WriteResult{OK: true}, nil
	}
	return WriteResult{OK: true, Value: v, Quality: 192}, nil // the device read it back as written
}

func (f *fakeCore) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

var testMap = []Point{
	{TagID: "run", Path: "Line 1/run", DataType: "bool", CommonAddress: 1, IOA: 1001, Type: typeSingle, Writable: true, CommandIOA: 6001},
	{TagID: "breaker", Path: "Line 1/breaker", DataType: "bool", CommonAddress: 1, IOA: 1002, Type: typeDouble, TimeTag: true, Group: 1, Writable: true, Select: true},
	{TagID: "tap", Path: "Line 1/tap", DataType: "int", CommonAddress: 1, IOA: 1003, Type: typeStep, Writable: true},
	{TagID: "flow", Path: "Line 1/flow", DataType: "float", CommonAddress: 1, IOA: 4001, Type: typeFloat, Deadband: 1, Writable: true, CommandIOA: 5001},
	{TagID: "level", Path: "Line 1/level", DataType: "int", CommonAddress: 1, IOA: 4002, Type: typeScaled, Group: 2},
	{TagID: "ratio", Path: "Line 1/ratio", DataType: "float", CommonAddress: 1, IOA: 4003, Type: typeNormalized, Writable: true},
	{TagID: "energy", Path: "Line 1/energy", DataType: "int", CommonAddress: 1, IOA: 7001, Type: typeTotal, Group: 1},
	{TagID: "lost", Path: "Line 2/level", DataType: "float", CommonAddress: 2, IOA: 4001, Type: typeFloat},
	{TagID: "flags", Path: "Line 2/flags", DataType: "int", CommonAddress: 2, IOA: 4002, Type: typeBitstring, Writable: true},
}

func val(id string, v any, q int) northbound.Value { return northbound.Value{ID: id, V: v, Q: q} }

func start(t *testing.T, core *fakeCore, cfg Config) (*Server, string) {
	t.Helper()
	if cfg.Points == nil {
		cfg.Points = testMap
	}
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	s := New(core, t.TempDir(), t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{
		val("run", true, 192), val("breaker", false, 192), val("tap", 3.0, 192), val("flow", 12.5, 192), val("level", 420.0, 192),
		val("ratio", 0.5, 192), val("energy", 70000.0, 192), val("lost", 3.0, 522), val("flags", 5.0, 192),
	})
	addr, err := s.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, addr.String()
}

// collector is a controlling station's handler: every ASDU the station sent.
type collector struct {
	mu  sync.Mutex
	got []*asdu.ASDU
}

func (c *collector) HandleASDU(a *asdu.ASDU) {
	c.mu.Lock()
	c.got = append(c.got, a)
	c.mu.Unlock()
}

// wait is the first ASDU (after those seen already) that matches, within 5 s.
func (c *collector) wait(t *testing.T, match func(*asdu.ASDU) bool) *asdu.ASDU {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, a := range c.got {
			if match(a) {
				c.mu.Unlock()
				return a
			}
		}
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("not received")
	return nil
}

func dial(t *testing.T, addr string, opts ...client.Option) (*client.Client, *collector) {
	t.Helper()
	col := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, addr, append([]client.Option{client.WithHandler(col)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, col
}

func objects(as []*asdu.ASDU) map[asdu.IOA]asdu.InformationObject {
	out := map[asdu.IOA]asdu.InformationObject{}
	for _, a := range as {
		for _, o := range a.Objects {
			out[o.Address()] = o
		}
	}
	return out
}

// Frames written and read by hand (not the library's codec): STARTDT, the end of initialisation of each station, a
// station interrogation of common address 1, its confirmation, the points as their types and the termination, as
// IEC 60870-5-104 lays them out.
func TestAStationInterrogationOnTheWire(t *testing.T) {
	_, addr := start(t, &fakeCore{}, Config{})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{0x68, 0x04, 0x07, 0x00, 0x00, 0x00}); err != nil { // STARTDT act
		t.Fatal(err)
	}
	read := func() []byte {
		head := make([]byte, 2)
		if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x68 {
			t.Fatalf("frame start: %v %x", err, head)
		}
		body := make([]byte, head[1])
		if _, err := io.ReadFull(conn, body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if f := read(); f[0] != 0x0B { // STARTDT con
		t.Fatalf("STARTDT con: % x", f)
	}
	// I frame N(S)=0 N(R)=0: C_IC_NA_1 (100), one object, cause activation (6), originator 0, CA 1, IOA 0, QOI 20.
	if _, err := conn.Write([]byte{0x68, 0x0E, 0, 0, 0, 0, 100, 0x01, 6, 0, 1, 0, 0, 0, 0, 20}); err != nil {
		t.Fatal(err)
	}
	type obj struct {
		typ   byte
		cause byte
		ioa   int
	}
	// The end-of-initialisation reports (one per station) travel the event queue, the interrogation's replies the
	// request path: the standard lets the one overtake the other, so only their number and the replies' own order count.
	var got []obj
	inits, terminated := 0, false
	for !terminated || inits < 2 {
		f := read()
		if f[0]&1 != 0 { // an S or U frame
			continue
		}
		a := f[4:]
		n := int(a[1] & 0x7F)
		ioa := int(a[6]) | int(a[7])<<8 | int(a[8])<<16
		if a[0] == 70 && a[2]&0x3F == 4 {
			inits++
			continue
		}
		got = append(got, obj{a[0], a[2] & 0x3F, ioa})
		terminated = terminated || a[2]&0x3F == 10
		if a[0] == 1 && n >= 1 && ioa == 1001 && a[9] != 0x01 { // SIQ: ON, good
			t.Fatalf("single point 1001: SIQ %02x", a[9])
		}
		if a[0] == 13 && ioa == 4001 {
			if v := binary.LittleEndian.Uint32(a[9:13]); v != 0x41480000 { // 12.5 as IEEE 754
				t.Fatalf("float 4001: %08x", v)
			}
		}
	}
	want := []obj{{100, 7, 0}, {1, 20, 1001}, {3, 20, 1002}, {5, 20, 1003}, {13, 20, 4001}, {11, 20, 4002}, {9, 20, 4003}, {100, 10, 0}}
	if inits != 2 {
		t.Fatalf("end of initialisation reports: %d, want 2", inits)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("interrogation\n got %v\nwant %v", got, want)
	}
}

// Station and group interrogation, a read, counter interrogation (a freeze keeps the value read after it), the
// gateway's qualities as IEC 104's.
func TestInterrogationReadAndCounters(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{})
	c, _ := dial(t, addr)
	ctx := context.Background()
	all, err := c.Interrogate(ctx, 1, asdu.QOIStation)
	if err != nil {
		t.Fatal(err)
	}
	got := objects(all)
	if sp := got[1001].(asdu.SinglePoint); !sp.Value || sp.Quality != 0 || !sp.Time.IsZero() {
		t.Fatalf("single point: %+v", sp)
	}
	if dp := got[1002].(asdu.DoublePoint); dp.Value != asdu.DoubleOff {
		t.Fatalf("double point: %+v", dp)
	}
	if _, ok := got[7001]; ok {
		t.Fatal("an integrated total answers counter interrogation, not station interrogation")
	}
	if g, _ := c.Interrogate(ctx, 1, asdu.QOIGroup(2)); len(objects(g)) != 1 || objects(g)[4002] == nil {
		t.Fatalf("group 2: %v", g)
	}
	other, err := c.Interrogate(ctx, 2, asdu.QOIStation)
	if err != nil {
		t.Fatal(err)
	}
	if mf := objects(other)[4001].(asdu.MeasuredFloat); mf.Quality != asdu.QualityInvalid|asdu.QualityNotTopical {
		t.Fatalf("a tag whose device is not connected: %v", mf.Quality)
	}
	r, err := c.Read(ctx, 1, 4002)
	if err != nil || r.First().(asdu.MeasuredScaled).Value != 420 {
		t.Fatalf("read: %v %v", r, err)
	}
	if _, err := c.Read(ctx, 1, 9999); !isNegative(err, asdu.CauseUnknownIOA) {
		t.Fatalf("read of no point: %v", err)
	}
	if _, err := c.Interrogate(ctx, 3, asdu.QOIStation); !isNegative(err, asdu.CauseUnknownCommonAddr) {
		t.Fatalf("an unknown station: %v", err)
	}

	counters, err := c.CounterInterrogate(ctx, 1, asdu.CounterGeneral, asdu.FreezeRead)
	if err != nil || objects(counters)[7001].(asdu.IntegratedTotal).Value != 70000 {
		t.Fatalf("counters: %v %v", counters, err)
	}
	if _, err := c.CounterInterrogate(ctx, 1, asdu.CounterGroup1, asdu.FreezeWithoutReset); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{val("energy", 70500.0, 192)})
	frozen, err := c.CounterInterrogate(ctx, 1, asdu.CounterGroup1, asdu.FreezeRead)
	if it := objects(frozen)[7001].(asdu.IntegratedTotal); err != nil || it.Value != 70000 || it.Sequence != 1 {
		t.Fatalf("the frozen counter: %+v %v", it, err)
	}
	if _, err := c.CounterInterrogate(ctx, 1, asdu.CounterGeneral, asdu.FreezeWithReset); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a reset of a device's counter: %v", err)
	}
}

func isNegative(err error, cause asdu.Cause) bool {
	var neg *iec104.NegativeError
	return errors.As(err, &neg) && neg.Cause() == cause
}

// Changes are reported spontaneously: a measured value past its deadband only, a time tag where the map asks; a
// quality change always; core's values lost: every point not topical.
func TestSpontaneousReports(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{})
	_, col := dial(t, addr)
	s.SetValues([]northbound.Value{val("flow", 12.9, 192)}) // within the deadband of 1
	s.SetValues([]northbound.Value{val("breaker", true, 192), val("flow", 14.0, 192), val("level", 421.0, 512)})
	dp := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_DP_TB_1 })
	if o := dp.First().(asdu.DoublePoint); o.Value != asdu.DoubleOn || o.Time.IsZero() {
		t.Fatalf("double point with its time tag: %+v", o)
	}
	mf := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_ME_NC_1 })
	if o := mf.First().(asdu.MeasuredFloat); o.Value != 14 || mf.Len() != 1 {
		t.Fatalf("the float past its deadband, once: %v", mf)
	}
	sc := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_ME_NB_1 })
	if o := sc.First().(asdu.MeasuredScaled); o.Quality != asdu.QualityInvalid {
		t.Fatalf("a bad value: %v", o.Quality)
	}
	s.SetStale()
	st := col.wait(t, func(a *asdu.ASDU) bool {
		return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_SP_NA_1 && a.First().(asdu.SinglePoint).Quality&asdu.QualityNotTopical != 0
	})
	if st.First().Address() != 1001 {
		t.Fatalf("not topical: %v", st)
	}
}

// Commands go through core's write path, named for the controlling station; a select-before-operate point refuses a
// direct execution and takes a selected one; a refusal is a negative confirmation; the read-back is reported back.
func TestCommands(t *testing.T) {
	core := &fakeCore{refuse: map[string]bool{"ratio": true}}
	_, addr := start(t, core, Config{SelectTimeout: 5})
	c, col := dial(t, addr)
	ctx := context.Background()
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: false}); err != nil {
		t.Fatal(err)
	}
	col.wait(t, func(a *asdu.ASDU) bool { return a.Type == asdu.C_SC_NA_1 && a.Cause == asdu.CauseActivationTerm })
	back := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseReturnRemote && a.Type == asdu.M_SP_NA_1 })
	if back.First().(asdu.SinglePoint).Value {
		t.Fatalf("return information: %v", back)
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1001, Value: true}); !isNegative(err, asdu.CauseUnknownIOA) {
		t.Fatalf("a command at the point's own address when its command has another: %v", err)
	}
	if err := c.Command(ctx, 1, asdu.SetpointScaled{IOA: 5001, Value: 3}); !isNegative(err, asdu.CauseUnknownType) {
		t.Fatalf("the wrong command for the point: %v", err)
	}
	// Select before operate.
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a direct execution of a select-before-operate point: %v", err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOff}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("an execution that is not the one selected: %v", err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn}); err != nil {
		t.Fatal(err)
	}
	// A selection cancelled.
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOff, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Deactivate(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOff, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOff}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("an execution after its selection was cancelled: %v", err)
	}
	// Step, set points (with a time tag too), bitstring.
	if err := c.Command(ctx, 1, asdu.StepCommand{IOA: 1003, Value: asdu.StepHigher}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.SetpointFloat{IOA: 5001, Value: 7.5, Time: asdu.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 2, asdu.BitstringCommand{IOA: 4002, Value: 0x81}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.SetpointNormalized{IOA: 4003, Value: asdu.NormalizedFromFloat(0.25)}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a write the gateway refused: %v", err)
	}
	want := []string{"run=false by 127.0.0.1", "breaker=true by 127.0.0.1", "tap=4 by 127.0.0.1", "flow=7.5 by 127.0.0.1", "flags=129 by 127.0.0.1"}
	if got := core.taken(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("writes\n got %v\nwant %v", got, want)
	}
}

// Clock synchronisation and test commands are confirmed; a threshold parameter becomes a point's deadband.
func TestSystemCommandsAndParameters(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{})
	c, col := dial(t, addr)
	ctx := context.Background()
	if err := c.ClockSync(ctx, 1, time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if cs := s.Status().LastClockSync; cs == nil || cs.OffsetMs < 1500 || cs.OffsetMs > 2500 {
		t.Fatalf("clock synchronisation: %+v", cs)
	}
	if err := c.TestCommand(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.Parameter(ctx, 1, asdu.ParameterFloat{IOA: 4001, Value: 10, Qualifier: asdu.ParameterThreshold}); err != nil {
		t.Fatal(err)
	}
	if err := c.Parameter(ctx, 1, asdu.ParameterFloat{IOA: 4001, Value: 10, Qualifier: asdu.ParameterHighLimit}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a high limit: %v", err)
	}
	if err := c.Parameter(ctx, 1, asdu.ParameterScaled{IOA: 4001, Value: 10, Qualifier: asdu.ParameterThreshold}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a scaled threshold of a float point: %v", err)
	}
	s.SetValues([]northbound.Value{val("flow", 20.0, 192)}) // 7.5 within the new threshold of 10
	s.SetValues([]northbound.Value{val("flow", 30.0, 192)})
	mf := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_ME_NC_1 })
	if v := mf.First().(asdu.MeasuredFloat).Value; v != 30 {
		t.Fatalf("after the threshold: %v", v)
	}
	if err := c.Parameter(ctx, 1, asdu.ParameterActivation{Qualifier: 1}); err != nil {
		t.Fatal(err)
	}
}

// A redundancy group has one started connection: the one started last takes over and gets the events; a client no
// group or allowlist names is turned away.
func TestRedundancyAndAllowlist(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{RedundancyGroups: []Group{{Name: "Centre", Allow: []string{"127.0.0.0/8"}}}})
	_, first := dial(t, addr)
	_, second := dial(t, addr)
	s.SetValues([]northbound.Value{val("run", false, 192)})
	second.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_SP_NA_1 })
	first.mu.Lock()
	for _, a := range first.got {
		if a.Cause == asdu.CauseSpontaneous {
			t.Fatalf("the connection taken over got %v", a)
		}
	}
	first.mu.Unlock()
	if q := s.Status().Queues; len(q) != 1 || q[0].Group != "Centre" {
		t.Fatalf("queues: %+v", q)
	}

	_, addr2 := start(t, &fakeCore{}, Config{Allow: []string{"10.0.0.0/24"}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr2); err == nil {
		_, err = c.Interrogate(ctx, 1, asdu.QOIStation)
		_ = c.Close()
		if err == nil {
			t.Fatal("a station not on the allowlist was served")
		}
	}
}

// A new config is taken while serving: a point removed answers "unknown object address", one added answers.
func TestConfigChangeWhileServing(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{})
	c, _ := dial(t, addr)
	ctx := context.Background()
	next := append([]Point(nil), testMap[1:]...)
	next = append(next, Point{TagID: "run", Path: "Line 1/run", DataType: "bool", CommonAddress: 1, IOA: 1100, Type: typeSingle})
	if err := s.SetConfig(Config{Version: 2, Points: next}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(ctx, 1, 1001); !isNegative(err, asdu.CauseUnknownIOA) {
		t.Fatalf("a point removed: %v", err)
	}
	if r, err := c.Read(ctx, 1, 1100); err != nil || !r.First().(asdu.SinglePoint).Value {
		t.Fatalf("a point added: %v %v", r, err)
	}
	if err := s.SetConfig(Config{Version: 3, Points: []Point{{TagID: "x", Path: "x", DataType: "string", CommonAddress: 1, IOA: 1, Type: typeFloat}}}); err == nil {
		t.Fatal("a text tag as a float was taken")
	}
}

// A single command's short and long pulse write the commanded state and, the pulse's time later, the opposite; the
// command terminates after it. Persistent (and no qualifier) write and hold, as does a double command's pulse (the
// device's output pulse: the state it commands stays); a reserved qualifier is refused.
func TestCommandQualifiers(t *testing.T) {
	core := &fakeCore{}
	_, addr := start(t, core, Config{ShortPulseMs: 150, LongPulseMs: 400})
	c, col := dial(t, addr)
	ctx := context.Background()
	terminated := func(n int) {
		t.Helper()
		waitFor(t, fmt.Sprintf("%d command terminations", n), func() bool {
			col.mu.Lock()
			defer col.mu.Unlock()
			k := 0
			for _, x := range col.got {
				if x.Cause == asdu.CauseActivationTerm && x.Type != asdu.C_IC_NA_1 {
					k++
				}
			}
			return k >= n
		})
	}
	at := time.Now()
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: true, Qualifier: asdu.QualifierShortPulse}); err != nil {
		t.Fatal(err)
	}
	terminated(1)
	if d := time.Since(at); d < 150*time.Millisecond {
		t.Fatalf("a short pulse terminated after %v", d)
	}
	at = time.Now()
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: true, Qualifier: asdu.QualifierLongPulse}); err != nil {
		t.Fatal(err)
	}
	terminated(2)
	if d := time.Since(at); d < 400*time.Millisecond {
		t.Fatalf("a long pulse terminated after %v", d)
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: true, Qualifier: asdu.QualifierPersistent}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn, Qualifier: asdu.QualifierShortPulse, Select: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 1002, Value: asdu.DoubleOn, Qualifier: asdu.QualifierShortPulse}); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: true, Qualifier: 9}); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("a reserved qualifier: %v", err)
	}
	terminated(4)
	time.Sleep(300 * time.Millisecond) // a double command's pulse writes nothing after it
	want := []string{"run=true by 127.0.0.1", "run=false by 127.0.0.1", "run=true by 127.0.0.1", "run=false by 127.0.0.1",
		"run=true by 127.0.0.1", "breaker=true by 127.0.0.1"}
	if got := core.taken(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("writes\n got %v\nwant %v", got, want)
	}
}

// Reset process: QRP 2 drops the time-tagged events the station's queue holds unsent (here behind a full k window),
// QRP 1 initialises the station again — confirmed, its connections closed, an end of initialisation (remote reset)
// for the next one, the counters' frozen values gone.
func TestResetProcess(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{})
	p := apci.DefaultParams()
	p.W, p.T2 = 1000, 2*time.Second // the controlling station acknowledges at t2 only: the station stops at k = 12
	c, col := dial(t, addr, client.WithParams(p))
	ctx := context.Background()
	for i := range 30 {
		s.SetValues([]northbound.Value{val("breaker", i%2 == 0, 192)})
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) { // the first ones are on their way
		col.mu.Lock()
		some := len(col.got) > 0
		col.mu.Unlock()
		if some {
			break
		}
	}
	if err := c.ResetProcess(ctx, 1, asdu.ResetPendingEvents); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.Status().Queues[0].Pending != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(2500 * time.Millisecond) // past another t2: anything left would have been sent
	col.mu.Lock()
	n := 0
	for _, a := range col.got {
		if a.Type == asdu.M_DP_TB_1 {
			n += len(a.Objects)
		}
	}
	col.mu.Unlock()
	if n == 0 || n >= 30 {
		t.Fatalf("%d of 30 time-tagged events reached the station: the unsent ones were not dropped", n)
	}
	if q := s.Status().Queues[0]; q.Pending != 0 {
		t.Fatalf("pending after the reset: %+v", q)
	}

	fresh, _ := dial(t, addr)
	if _, err := fresh.CounterInterrogate(ctx, 1, asdu.CounterGeneral, asdu.FreezeWithoutReset); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ResetProcess(ctx, 1, asdu.ResetProcessGeneral); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the station to close its connections", func() bool { return len(s.Status().Sessions) == 0 })
	_, after := dial(t, addr)
	eoi := after.wait(t, func(a *asdu.ASDU) bool { return a.Type == asdu.M_EI_NA_1 })
	if e := eoi.First().(asdu.EndOfInitialization); e.Cause != asdu.InitRemoteReset {
		t.Fatalf("end of initialisation: %+v", e)
	}
	s.SetValues([]northbound.Value{val("energy", 70100.0, 192)})
	cl, _ := dial(t, addr)
	counters, err := cl.CounterInterrogate(ctx, 1, asdu.CounterGeneral, asdu.FreezeRead)
	if it := objects(counters)[7001].(asdu.IntegratedTotal); err != nil || it.Value != 70100 || it.Sequence != 0 {
		t.Fatalf("after the reset the counter reads live, sequence 0: %+v %v", it, err)
	}
	if err := cl.ResetProcess(ctx, 1, 7); !isNegative(err, asdu.CauseActivationCon) {
		t.Fatalf("an unknown qualifier: %v", err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
