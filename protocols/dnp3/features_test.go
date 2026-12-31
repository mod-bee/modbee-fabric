// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/link"
	"github.com/otfabric/go-dnp3/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// plant is an outstation that keeps what it is asked to do, for the tests to check.
type plant struct {
	server.NopHandler
	s *server.Server

	mu       sync.Mutex
	crobs    []app.CROB
	restarts []bool
	times    []time.Time
	apps     []string
	written  map[uint8]app.Attribute
	activate []string
	refuses  app.CommandStatus // what it answers a control with, when not success
	stuck    bool              // its outputs keep their state
}

func (p *plant) operated() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.crobs)
}

func (p *plant) Select(context.Context, server.Command) app.CommandStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refuses
}

func (p *plant) Operate(_ context.Context, cmd server.Command, _ server.OperateType) app.CommandStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refuses != app.StatusSuccess {
		return p.refuses
	}
	switch v := cmd.Value.(type) {
	case app.CROB:
		p.crobs = append(p.crobs, v)
		if p.stuck {
			break
		}
		if v.Op == app.OpLatchOn || v.Op == app.OpLatchOff {
			_ = p.s.Database().UpdateBinaryOutput(cmd.Index, app.Binary{Value: v.Op == app.OpLatchOn, Flags: app.FlagOnline})
		}
	case app.AnalogOutput:
		_ = p.s.Database().UpdateAnalogOutput(cmd.Index, app.Analog{Value: v.Value, Flags: app.FlagOnline})
	}
	return app.StatusSuccess
}

func (p *plant) Restart(_ context.Context, cold bool) (time.Duration, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restarts = append(p.restarts, cold)
	return 1500 * time.Millisecond, nil
}

func (p *plant) SetTime(_ context.Context, t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.times = append(p.times, t)
}

func (p *plant) Application(_ context.Context, fc app.FunctionCode, hs []app.Header) app.IIN {
	p.mu.Lock()
	defer p.mu.Unlock()
	name := fc.String()
	for _, h := range hs {
		for _, o := range h.Objects {
			if r, ok := o.Value.(app.Raw); ok {
				name += " " + string(r.Data)
			}
		}
	}
	p.apps = append(p.apps, name)
	return 0
}

func (p *plant) ActivateConfig(_ context.Context, hs []app.Header) (app.ActivateConfigStatus, app.IIN) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range hs {
		for _, o := range h.Objects {
			if f, ok := o.Value.(app.FileSpecification); ok {
				p.activate = append(p.activate, f.Name)
			}
		}
	}
	return app.ActivateConfigStatus{Results: []app.ActivateConfigResult{{Code: 0}}}, 0
}

func (p *plant) WriteAttribute(_ context.Context, v uint8, a app.Attribute) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.written[v] = a
	return nil
}

func (p *plant) WriteOctetString(context.Context, uint32, []byte) error { return nil }

// plantAt runs a fuller outstation than outstationAt: every point type the master reads, attributes, files, outputs
// that report their commands, and the handlers of restarts, time, applications and configurations.
func plantAt(t *testing.T, extra ...server.Option) (*plant, int) {
	t.Helper()
	p := &plant{written: map[uint8]app.Attribute{}}
	files := fstest.MapFS{"logs/today.txt": {Data: []byte("breaker 1 tripped\n"), ModTime: time.Unix(1_700_000_000, 0)},
		"config.xml": {Data: []byte("<config/>")}}
	opts := append([]server.Option{server.WithAddress(link.Address(10)), server.WithMasters(link.Address(1)), server.WithHandler(p),
		server.WithAttributes(map[uint8]app.Attribute{app.AttrManufacturerName: app.StringAttribute("Acme"),
			app.AttrProductNameAndModel: app.StringAttribute("RTU-9"), app.AttrNumAnalogInputs: app.UintAttribute(2),
			app.AttrUserLocation: app.StringAttribute("Bay 3")}),
		server.WithAttributeSet(5, map[uint8]app.Attribute{7: app.FloatAttribute(2.5)}),
		server.WithFileServer(server.FSFileServer{FS: files}), server.WithUnsolicited(server.Unsolicited{Enabled: true})}, extra...)
	out, err := server.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	p.s = out
	db := out.Database()
	c1 := server.PointConfig{Class: 1}
	for _, err := range []error{
		db.AddAnalogInput(0, server.PointConfig{Class: 2, StaticVariation: 5, EventVariation: 7, Deadband: 0.5}, app.Analog{Value: 11.05, Flags: app.FlagOnline}),
		db.AddFrozenAnalogInput(0, server.PointConfig{Class: 2, StaticVariation: 7}, app.Analog{Value: 0, Flags: app.FlagOnline}),
		db.AddCounter(0, c1, app.Counter{Value: 1234, Flags: app.FlagOnline}),
		db.AddFrozenCounter(0, c1, app.Counter{Value: 0, Flags: app.FlagOnline}),
		db.AddBinaryOutput(0, server.PointConfig{Class: 1, CommandEventClass: 3}, app.Binary{Flags: app.FlagOnline}),
		db.AddAnalogOutput(0, server.PointConfig{Class: 1, StaticVariation: 3, CommandEventClass: 3}, app.Analog{Value: 2.5, Flags: app.FlagOnline}),
		db.AddOctetString(0, c1, []byte("feeder 1")),
		db.Add(server.TimeAndInterval, 0, server.PointConfig{}, app.AbsoluteTime{Time: app.TimestampOf(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), Interval: 15, Units: 2}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = out.Serve(l) }()
	t.Cleanup(func() { _ = out.Close() })
	return p, l.Addr().(*net.TCPAddr).Port
}

func dial(t *testing.T, cfg string) *conn {
	t.Helper()
	c, err := New().Dial(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func opts(it *pb.Item, o string) *pb.Item { it.OptionsJson = o; return it }

func write(t *testing.T, c *conn, it *pb.Item, v *pb.Value) {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: v}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("write %s: %v %v", it.GetAddress(), st, err)
	}
}

func read(t *testing.T, c *conn, it *pb.Item) (any, uint32) {
	t.Helper()
	vs, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := drv.FromValue(vs[0])
	return v, vs[0].GetQuality()
}

var (
	on   = &pb.Value{V: &pb.Value_B{B: true}}
	off  = &pb.Value{V: &pb.Value_B{B: false}}
	text = func(s string) *pb.Value { return &pb.Value{V: &pb.Value_S{S: s}} }
	num  = func(f float64) *pb.Value { return &pb.Value{V: &pb.Value_D{D: f}} }
)

func TestEveryPointTypeIsReadAndWritten(t *testing.T) {
	_, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"eventScanMs":200}`, port))
	if v, q := read(t, c, item(1, "analog-deadband:0", pb.WireType_FLOAT64)); v != 0.5 || q != drv.QualityGood {
		t.Errorf("deadband %v %d", v, q)
	}
	write(t, c, item(1, "db:0", pb.WireType_FLOAT32), num(1.25))
	if v, _ := read(t, c, item(1, "db:0", pb.WireType_FLOAT64)); v != 1.25 {
		t.Errorf("deadband after the write %v", v)
	}
	if v, _ := read(t, c, item(2, "octet-string:0", pb.WireType_STRING)); v != "feeder 1" {
		t.Errorf("octet string %v", v)
	}
	write(t, c, item(2, "os:0", pb.WireType_STRING), text("feeder 9"))
	if v, _ := read(t, c, item(2, "os:0", pb.WireType_STRING)); v != "feeder 9" {
		t.Errorf("octet string after the write %v", v)
	}
	if v, _ := read(t, c, item(3, "time-interval:0", pb.WireType_DATETIME)); v != "2026-01-02T03:04:05Z" {
		t.Errorf("time and interval %v", v)
	}
	if v, _ := read(t, c, item(3, "ti:0", pb.WireType_JSON)); fmt.Sprint(v.(map[string]any)["interval"]) != "15" {
		t.Errorf("time and interval as JSON %v", v)
	}

	// Freezes copy the running value into the frozen point.
	write(t, c, item(4, "freeze:counter", pb.WireType_BOOL), on)
	write(t, c, item(5, "freeze:analog-input:0", pb.WireType_BOOL), on)
	write(t, c, item(6, "integrity-poll", pb.WireType_BOOL), on)
	if v, _ := read(t, c, item(7, "frozen-counter:0", pb.WireType_UINT32)); v != uint64(1234) {
		t.Errorf("frozen counter %v", v)
	}
	if v, _ := read(t, c, item(8, "frozen-analog-input:0", pb.WireType_FLOAT32)); v.(float64) < 11 || v.(float64) > 11.1 {
		t.Errorf("frozen analog input %v", v)
	}
	write(t, c, item(9, "freeze-clear:ctr:0", pb.WireType_BOOL), on)
	write(t, c, item(9, "freeze-at-time:counter", pb.WireType_DATETIME), text(time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))

	// Controls report command events (g13, g43) with what was commanded.
	write(t, c, item(10, "bo:0", pb.WireType_BOOL), on)
	write(t, c, item(11, "ao:0", pb.WireType_FLOAT32), num(7.5))
	write(t, c, item(12, "event-poll", pb.WireType_UINT8), &pb.Value{V: &pb.Value_U{U: 3}})
	if v, _ := read(t, c, item(13, "binary-command-event:0", pb.WireType_BOOL)); v != true {
		t.Errorf("binary command event %v", v)
	}
	// The outstation reports it in its default variation, a 32-bit integer.
	if v, _ := read(t, c, item(14, "analog-command-event:0", pb.WireType_FLOAT64)); v.(float64) < 7 || v.(float64) > 8 {
		t.Errorf("analog command event %v", v)
	}
	// Writing an input is refused, with why.
	st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "fai:0", pb.WireType_FLOAT64), Value: num(1)}})
	if st[0].GetOk() || !strings.Contains(st[0].GetError(), "read only") {
		t.Errorf("a write of a frozen analog input: %v", st)
	}
}

func TestBinaryOutputCommands(t *testing.T) {
	p, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"control":"direct"}`, port))
	write(t, c, opts(item(1, "bo:0", pb.WireType_BOOL), `{"operation":"pulse","onTimeMs":250,"offTimeMs":100,"count":3}`), on)
	write(t, c, opts(item(1, "bo:0", pb.WireType_BOOL), `{"operation":"trip-close"}`), off)
	write(t, c, opts(item(1, "bo:0", pb.WireType_BOOL), `{"mode":"direct-no-ack"}`), on)
	time.Sleep(200 * time.Millisecond) // nothing answers a no-ack control
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.crobs) != 3 {
		t.Fatalf("controls %v", p.crobs)
	}
	if c := p.crobs[0]; c.Op != app.OpPulseOn || c.OnTime != 250 || c.OffTime != 100 || c.Count != 3 {
		t.Errorf("pulse %v", c)
	}
	if c := p.crobs[1]; c.Op != app.OpPulseOn || c.TripClose != app.TCCTrip {
		t.Errorf("trip %v", c)
	}
	if c := p.crobs[2]; c.Op != app.OpLatchOn {
		t.Errorf("latch, no ack %v", c)
	}
	if _, err := (Protocol{}).Validate(opts(item(1, "bo:0", pb.WireType_BOOL), `{"operation":"blink"}`)); err == nil {
		t.Error("an unknown operation was accepted")
	}
}

func TestOperations(t *testing.T) {
	p, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000}`, port))
	write(t, c, item(1, "cold-restart", pb.WireType_UINT32), on)
	if v, _ := read(t, c, item(1, "cold-restart", pb.WireType_UINT32)); v != uint64(1500) {
		t.Errorf("cold restart's delay %v", v)
	}
	write(t, c, item(2, "warm-restart", pb.WireType_BOOL), on)
	at := "2026-03-04T05:06:07Z"
	write(t, c, item(3, "time-sync", pb.WireType_DATETIME), text(at))
	write(t, c, item(3, "time-sync", pb.WireType_STRING), text("non-lan"))
	write(t, c, item(3, "time-sync", pb.WireType_BOOL), on)
	write(t, c, item(4, "start-application", pb.WireType_STRING), text("logic"))
	write(t, c, item(4, "save-config", pb.WireType_BOOL), on)
	write(t, c, item(5, "activate-config", pb.WireType_STRING), text("config.xml"))
	write(t, c, item(6, "disable-unsolicited", pb.WireType_BOOL), on)
	write(t, c, item(6, "enable-unsolicited", pb.WireType_UINT8), &pb.Value{V: &pb.Value_U{U: 2}})
	write(t, c, item(7, "assign-class:ai:0", pb.WireType_UINT8), &pb.Value{V: &pb.Value_U{U: 3}})
	write(t, c, item(8, "clear-restart", pb.WireType_BOOL), on)
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.restarts) != 2 || !p.restarts[0] || p.restarts[1] {
		t.Errorf("restarts %v", p.restarts)
	}
	if len(p.times) != 3 || !p.times[0].Equal(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)) {
		t.Errorf("times %v", p.times)
	}
	if strings.Join(p.apps, ",") != "START_APPL logic,SAVE_CONFIG" || strings.Join(p.activate, ",") != "config.xml" {
		t.Errorf("applications %v, configurations %v", p.apps, p.activate)
	}
}

func TestAttributesAndFiles(t *testing.T) {
	p, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000}`, port))
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "Acme RTU-9") {
		t.Errorf("identity %q", id)
	}
	if v, _ := read(t, c, item(1, "attribute:233", pb.WireType_UINT32)); v != uint64(2) {
		t.Errorf("analog inputs %v", v)
	}
	if v, _ := read(t, c, item(1, "attribute:5.7", pb.WireType_FLOAT64)); v != 2.5 {
		t.Errorf("attribute 7 of set 5: %v", v)
	}
	write(t, c, item(2, "attribute:245", pb.WireType_STRING), text("Bay 4"))
	p.mu.Lock()
	if p.written[245].Text() != "Bay 4" {
		t.Errorf("written attribute %v", p.written)
	}
	p.mu.Unlock()

	if v, _ := read(t, c, item(3, "file:/logs/today.txt", pb.WireType_STRING)); v != "breaker 1 tripped\n" {
		t.Errorf("file %q", v)
	}
	if v, _ := read(t, c, item(3, "file:/logs/today.txt", pb.WireType_JSON)); v.(map[string]any)["size"] != float64(18) {
		t.Errorf("file description %v", v)
	}
	v, _ := read(t, c, item(4, "directory:/", pb.WireType_JSON))
	if raw, _ := json.Marshal(v); !strings.Contains(string(raw), `"config.xml"`) || !strings.Contains(string(raw), `"directory"`) {
		t.Errorf("directory %s", raw)
	}

	var nodes []string
	collect := func(from string) {
		_ = c.Browse(context.Background(), &pb.BrowseRequest{From: from}, func(n *pb.BrowseNode) error {
			nodes = append(nodes, n.GetAddress())
			return nil
		})
	}
	for _, f := range []string{"", "points", "points/analog-input", "attributes", "directory:/", "directory:/logs", "operations"} {
		collect(f)
	}
	all := strings.Join(nodes, " ")
	for _, want := range []string{"points/counter", "analog-input:0", "attribute:252", "file:/config.xml", "file:/logs/today.txt", "freeze:counter"} {
		if !strings.Contains(all, want) {
			t.Errorf("browse has no %s: %s", want, all)
		}
	}
}

func TestIndicationsBatchesAndEventLimits(t *testing.T) {
	p, port := plantAt(t)
	_ = p.s.Database().AddBinaryOutput(1, server.PointConfig{Class: 1}, app.Binary{Flags: app.FlagOnline})
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"maxEventsPerPoll":2,"eventScanMs":100}`, port))
	// IIN1.7, the restart, is cleared on connect; IIN1.4 asks for the time until it is set.
	if v, q := read(t, c, item(1, "internal-indication:7", pb.WireType_BOOL)); v != false || q != drv.QualityGood {
		t.Errorf("IIN1.7 %v %d", v, q)
	}
	// Two outputs in one batch go in one request, each confirmed.
	st, err := c.Write(context.Background(), []*pb.WriteItem{
		{Item: item(2, "bo:0", pb.WireType_BOOL), Value: on}, {Item: item(3, "bo:1", pb.WireType_BOOL), Value: on},
		{Item: item(4, "os:0", pb.WireType_STRING), Value: text("batched")},
	})
	if err != nil || !st[0].GetOk() || !st[1].GetOk() || !st[2].GetOk() {
		t.Fatalf("batch %v %v", st, err)
	}
	if v, _ := read(t, c, item(3, "bo:1", pb.WireType_BOOL)); v != true {
		t.Errorf("BO 1 after the batch %v", v)
	}
	// Events still arrive when each poll takes at most two of a class.
	for i := 0; i < 5; i++ {
		_ = p.s.Database().UpdateCounter(0, app.Counter{Value: uint32(2000 + i), Flags: app.FlagOnline})
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if v, _ := read(t, c, item(5, "ctr:0", pb.WireType_UINT32)); v == uint64(2004) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the last counter event never came")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A double-bit input read as a bool is on or off at its ends only: between them (0) and faulty (3) it has no value,
// whatever its flags say.
func TestADoubleBitIsOnOrOffAtItsEndsOnly(t *testing.T) {
	cn := &conn{last: map[string]report{}, listeners: map[int]func(string, report){}}
	for code, want := range map[app.DoubleBit]any{app.DoubleBitOff: false, app.DoubleBitOn: true, app.DoubleBitIntermediate: nil, app.DoubleBitIndeterminate: nil} {
		cn.keep([]client.Measurement{{Index: 0, GV: app.G3V2, Value: app.DoubleBitBinary{Value: code, Flags: app.FlagOnline}}})
		v := value(&pb.Item{WireType: pb.WireType_BOOL}, cn.last["dbi:0"])
		if want == nil {
			if v.GetV() != nil || v.GetQuality() != drv.QualityBad {
				t.Errorf("%v read as %v, want no value, bad", code, v)
			}
			continue
		}
		if b, ok := v.GetV().(*pb.Value_B); !ok || b.B != want || v.GetQuality() != drv.QualityGood {
			t.Errorf("%v read as %v, want a good %v", code, v, want)
		}
	}
}

// Read as a number it is the code the device told, in every position, and as good as its flags say.
func TestADoubleBitReadAsANumberIsItsCode(t *testing.T) {
	cn := &conn{last: map[string]report{}, listeners: map[int]func(string, report){}}
	for _, code := range []app.DoubleBit{app.DoubleBitIntermediate, app.DoubleBitOff, app.DoubleBitOn, app.DoubleBitIndeterminate} {
		for _, flags := range []app.Flags{app.FlagOnline, 0} {
			want := qualityOf(flags, false)
			cn.keep([]client.Measurement{{Index: 0, GV: app.G3V2, Value: app.DoubleBitBinary{Value: code, Flags: flags}}})
			v := value(&pb.Item{WireType: pb.WireType_UINT8}, cn.last["dbi:0"])
			if u, ok := v.GetV().(*pb.Value_U); !ok || u.U != uint64(code) || v.GetQuality() != want {
				t.Errorf("%v with flags %v read as %v, want %d, %v", code, flags, v, code, want)
			}
		}
	}
}

func TestValuesOfEachType(t *testing.T) {
	for _, c := range []struct {
		in   any
		w    pb.WireType
		want any
	}{
		{app.BCD{Value: 1234, Negative: true}, pb.WireType_INT64, int64(-1234)}, {app.BCD{Value: 99}, pb.WireType_UINT64, uint64(99)},
		{app.BCD{Value: 5}, pb.WireType_FLOAT64, 5.0}, {uint32(7), pb.WireType_UINT8, uint64(7)}, {uint8(2), pb.WireType_BOOL, true},
		{uint8(1), pb.WireType_UINT8, uint64(1)}, {[]byte("ab"), pb.WireType_STRING, "ab"}, {uint32(4294967295), pb.WireType_INT32, int64(-1)},
	} {
		if got := coerce(c.in, c.w); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%v as %v: %v, want %v", c.in, c.w, got, c.want)
		}
	}
	// A virtual terminal's event data is taken from any response, unsolicited ones too.
	cn := &conn{last: map[string]report{}, listeners: map[int]func(string, report){}}
	cn.HandleFragment(client.ResponseInfo{Unsolicited: true}, &app.Fragment{Headers: []app.Header{app.Indexed(app.OctetStringGV(113, 2),
		app.Object{Index: 3, Value: app.OctetString{Data: []byte("ok")}})}})
	if r := cn.last["vt:3"]; string(r.value.([]byte)) != "ok" {
		t.Errorf("virtual terminal 3: %v", r)
	}
	for _, bad := range []string{"iin:16", "internal-indication:01", "attribute:254", "freeze:bi", "file:"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// A broadcast reaches the outstation without an answer: a freeze sent to every outstation on the line.
func TestBroadcast(t *testing.T) {
	_, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"eventScanMs":100}`, port))
	write(t, c, opts(item(1, "freeze:counter", pb.WireType_BOOL), `{"broadcast":"no-confirm"}`), on)
	deadline := time.Now().Add(3 * time.Second)
	for {
		write(t, c, item(2, "integrity-poll", pb.WireType_BOOL), on)
		if v, _ := read(t, c, item(3, "frozen-counter:0", pb.WireType_UINT32)); v == uint64(1234) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the broadcast freeze did not freeze the counter")
		}
		time.Sleep(100 * time.Millisecond)
	}
	st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: opts(item(4, "integrity-poll", pb.WireType_BOOL), `{"broadcast":"confirm"}`), Value: on}})
	if st[0].GetOk() || !strings.Contains(st[0].GetError(), "cannot be broadcast") {
		t.Errorf("a broadcast poll: %v", st)
	}
}

// An outstation answers time and interval only when it is read (class polls leave it out): a subscription reads it at
// its period, so a subscribed point has its value without a read of its own.
func TestASubscribedTimeIntervalIsReadAtTheSubscriptionsPeriod(t *testing.T) {
	_, port := plantAt(t)
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"eventScanMs":200}`, port))
	got := make(chan *pb.Value, 8)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "time-interval:0", pb.WireType_DATETIME)}, 200,
		func(vs []*pb.Value) {
			for _, v := range vs {
				got <- v
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case v := <-got:
		if x, _ := drv.FromValue(v); x != "2026-01-02T03:04:05Z" || v.GetQuality() != drv.QualityGood {
			t.Fatalf("time and interval %v quality %d", x, v.GetQuality())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a subscribed time and interval never had a value")
	}
}
