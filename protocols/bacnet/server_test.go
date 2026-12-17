// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/bbmd"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/server"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// These tests run the driver against go-bacnet's own server (a BACnet device on loopback, with its BBMD): every
// client service the driver uses, end to end over UDP.

// rig is a device on loopback and what its hooks saw.
type rig struct {
	srv  *server.Server
	port int
	ai   *object.Point
	tl   *object.TrendLog
	mu   sync.Mutex
	seen []string // hooks called: "time-sync 2026-…", "reinitialize 1", …
}

func (r *rig) saw(s string) {
	r.mu.Lock()
	r.seen = append(r.seen, s)
	r.mu.Unlock()
}

func (r *rig) hooks() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.seen, "; ")
}

func freePort(t *testing.T) int {
	t.Helper()
	u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	return u.LocalAddr().(*net.UDPAddr).Port
}

// must is a fixture's value; a fixture that cannot be built ends the test binary.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func startRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{port: freePort(t)}
	dev := must(object.NewDevice(object.DeviceConfig{Instance: 1234, Name: "dev-1234", VendorID: 999, VendorName: "otfabric", ModelName: "go-bacnet server", FirmwareRevision: "1.0"}))
	av := must(object.NewAnalogValue(object.PointConfig{Instance: 1, Name: "AV1", Units: 62, Value: 21.5, Commandable: true}))
	r.ai = must(object.NewAnalogInput(object.PointConfig{Instance: 1, Name: "AI1", Units: 62, Value: 10, Events: &object.EventConfig{
		NotificationClass: 1, EventEnable: object.EnableToOffNormal | object.EnableToNormal | object.EnableToFault, NotifyType: object.NotifyAlarm,
		HighLimit: 50, LowLimit: -10, Deadband: 1, LimitEnable: object.LimitEnableHigh | object.LimitEnableLow}}))
	bv := must(object.NewBinaryValue(object.PointConfig{Instance: 1, Name: "BV1", Commandable: true}))
	nc := must(object.NewNotificationClass(object.NotificationClassConfig{Instance: 1, Name: "NC1", AckRequired: 7}))
	week := gobacnet.WeeklySchedule{}
	week[0].DaySchedule = []gobacnet.ScheduledTimeValue{{Time: gobacnet.Time{Hour: 8}, Value: gobacnet.RealValue(21)}, {Time: gobacnet.Time{Hour: 17}, Value: gobacnet.NullValue()}}
	sch := must(object.NewSchedule(object.ScheduleConfig{Instance: 1, Name: "SCH1", Weekly: week, Default: gobacnet.RealValue(18),
		EffectivePeriod: &gobacnet.DateRange{Start: gobacnet.Date{Year: 126, Month: 1, Day: 1, Weekday: 4}, End: gobacnet.Date{Year: 126, Month: 12, Day: 31, Weekday: 4}}}))
	cal := must(object.NewCalendar(object.CalendarConfig{Instance: 1, Name: "CAL1", DateList: []gobacnet.CalendarEntry{
		{Choice: gobacnet.CalendarEntryDate, Date: gobacnet.Date{Year: 126, Month: 12, Day: 25, Weekday: 5}}}}))
	src := av.Identifier()
	r.tl = must(object.NewTrendLog(object.TrendLogConfig{Instance: 1, Name: "TL1", BufferSize: 100, Enable: true}))
	stream := must(object.NewFile(object.FileConfig{Instance: 1, Name: "F1", Data: []byte("hello"), MaxSize: 1 << 16}))
	records := must(object.NewFile(object.FileConfig{Instance: 2, Name: "F2", Record: true, Records: [][]byte{{1, 2}, {3}}, MaxSize: 64}))
	view := must(object.NewStructuredView(object.StructuredViewConfig{Instance: 1, Name: "Plant", Subordinates: []object.DeviceObjectReference{{Object: src}}}))
	for _, o := range []object.Object{av, r.ai, bv, nc, sch, cal, r.tl, stream, records, view} {
		if err := dev.Add(o); err != nil {
			t.Fatal(err)
		}
	}
	dev.RegisterFactory(gobacnet.ObjectTypeAnalogValue, func(instance uint32, name string) (object.Object, error) {
		return object.NewAnalogValue(object.PointConfig{Instance: instance, Name: name})
	})
	self := bip.NewEndpoint(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(r.port)))
	bb := must(bbmd.New(bbmd.Config{Self: self, BDT: []bvlc.BDTEntry{must(bvlc.NewBDTEntry(self, bvlc.IPv4Mask{255, 255, 255, 255}))}}))
	r.srv = must(server.New(dev, server.WithLocalAddr(fmt.Sprintf("127.0.0.1:%d", r.port)), server.WithBBMD(bb),
		server.WithHooks(server.Hooks{
			TimeSync: func(ts service.TimeSynchronization, utc bool) {
				r.saw(fmt.Sprintf("time-sync utc=%v %s %s", utc, dateText(ts.Date), timeText(ts.Time)))
			},
			Reinitialize: func(_ context.Context, st service.ReinitializedStateOfDevice) error {
				r.saw(fmt.Sprintf("reinitialize %d", st))
				return nil
			},
			PrivateTransfer: func(_ context.Context, p service.PrivateTransfer, confirmed bool) ([]gobacnet.Element, error) {
				r.saw(fmt.Sprintf("private-transfer %d/%d confirmed=%v params=%d", p.VendorID, p.ServiceNumber, confirmed, len(p.ServiceParameters)))
				return nil, nil
			},
			TextMessage: func(_ context.Context, m service.TextMessage, confirmed bool) error {
				r.saw(fmt.Sprintf("text-message %q confirmed=%v", m.Message, confirmed))
				return nil
			},
			WriteGroup: func(_ context.Context, w service.WriteGroup) { r.saw(fmt.Sprintf("write-group %d", w.GroupNumber)) },
		})))
	t.Cleanup(func() { _ = r.srv.Close() })
	return r
}

func (r *rig) config(extra string) string {
	return fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"deviceInstance":1234,"timeoutMs":2000%s}`, r.port, extra)
}

func (r *rig) dial(t *testing.T, extra string) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, r.config(extra))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

var nextID uint32

func pt(address string, w pb.WireType) *pb.Item {
	nextID++
	return &pb.Item{ItemId: nextID, Address: address, WireType: w, BitIndex: -1, Count: 1}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// read reads one point and returns its value (failing the test on a bad one).
func read(t *testing.T, c *conn, it *pb.Item) any {
	t.Helper()
	vals, err := c.Read(ctxT(t), []*pb.Item{it})
	if err != nil {
		t.Fatalf("%s: %v", it.Address, err)
	}
	if vals[0].GetQuality() != drv.QualityGood {
		t.Fatalf("%s reads bad (%d)", it.Address, vals[0].GetQuality())
	}
	v, err := drv.FromValue(vals[0])
	if err != nil {
		t.Fatalf("%s: %v", it.Address, err)
	}
	return v
}

func writeValue(t *testing.T, c *conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	return writeAll(t, c, []*pb.Item{it}, []any{v})[0]
}

func writeAll(t *testing.T, c *conn, its []*pb.Item, vs []any) []*pb.WriteStatus {
	t.Helper()
	ws := make([]*pb.WriteItem, len(its))
	for i, it := range its {
		ws[i] = &pb.WriteItem{Item: it, Value: drv.ToValue(it.ItemId, vs[i], 0)}
	}
	st, err := c.Write(ctxT(t), ws)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTheDeviceSaysWhoItIs(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, "")
	id, err := c.Identity(ctxT(t))
	if err != nil || id != `BACnet device 1234, "dev-1234" (otfabric, go-bacnet server, 1.0)` {
		t.Fatalf("%q, %v", id, err)
	}
}

// Every property reads whole as json, in its own shape; a value a read gives writes back.
func TestStructuresReadAndWriteBack(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, "")
	pa := read(t, c, pt("analog-value,1/priority-array", pb.WireType_JSON)).([]any)
	if len(pa) != 16 || pa[7] != nil {
		t.Fatalf("priority array %v", pa)
	}
	if got := jsonText(t, read(t, c, pt("analog-value,1/status-flags", pb.WireType_JSON))); got != `{"fault":false,"inAlarm":false,"outOfService":false,"overridden":false}` {
		t.Fatalf("status flags %s", got)
	}
	if got := read(t, c, pt("device,1234/object-list", pb.WireType_JSON)).([]any); len(got) != 11 || got[0] != map[string]any{"object": "device,1234"}["object"] && fmt.Sprint(got[0]) != "map[object:device,1234]" {
		t.Fatalf("object list %v", got)
	}
	week := pt("schedule,1/weekly-schedule", pb.WireType_JSON)
	if got := jsonText(t, read(t, c, week)); !strings.HasPrefix(got, `[[{"time":"08:00:00.00","value":21},{"time":"17:00:00.00","value":null}],[],`) {
		t.Fatalf("weekly schedule %s", got)
	}
	var mine []any
	if err := json.Unmarshal([]byte(`[[{"time":"07:30","value":20.5}],[],[],[],[{"time":"06:00","value":19}],[],[]]`), &mine); err != nil {
		t.Fatal(err)
	}
	if st := writeValue(t, c, week, mine); !st.Ok {
		t.Fatalf("weekly schedule write: %s", st.Error)
	}
	if got := jsonText(t, read(t, c, week)); got != `[[{"time":"07:30:00.00","value":20.5}],[],[],[],[{"time":"06:00:00.00","value":19}],[],[]]` {
		t.Fatalf("weekly schedule after the write %s", got)
	}
	exc := pt("schedule,1/exception-schedule", pb.WireType_JSON)
	var events []any
	if err := json.Unmarshal([]byte(`[{"date":"2026-12-25","values":[{"time":"00:00","value":16}],"priority":1},
		{"from":"2026-08-01","to":"2026-08-14","values":[],"priority":8},{"calendar":"calendar,1","values":[{"time":"12:00","value":17}],"priority":4}]`), &events); err != nil {
		t.Fatal(err)
	}
	if st := writeValue(t, c, exc, events); !st.Ok {
		t.Fatalf("exception schedule write: %s", st.Error)
	}
	if got := jsonText(t, read(t, c, exc)); got != `[{"date":"2026-12-25","priority":1,"values":[{"time":"00:00:00.00","value":16}]},`+
		`{"from":"2026-08-01","priority":8,"to":"2026-08-14","values":[]},{"calendar":"calendar,1","priority":4,"values":[{"time":"12:00:00.00","value":17}]}]` {
		t.Fatalf("exception schedule %s", got)
	}
	if got := jsonText(t, read(t, c, pt("schedule,1/effective-period", pb.WireType_JSON))); got != `{"from":"2026-01-01","to":"2026-12-31"}` {
		t.Fatalf("effective period %s", got)
	}
	dates := pt("calendar,1/date-list", pb.WireType_JSON)
	if got := jsonText(t, read(t, c, dates)); got != `[{"date":"2026-12-25"}]` {
		t.Fatalf("date list %s", got)
	}
	var list []any
	_ = json.Unmarshal([]byte(`[{"date":"*-01-01"},{"from":"2026-08-01","to":"2026-08-14"},{"weekNDay":{"month":"*","week":"*","day":7}}]`), &list)
	if st := writeValue(t, c, dates, list); !st.Ok {
		t.Fatalf("date list write: %s", st.Error)
	}
	if got := jsonText(t, read(t, c, dates)); got != `[{"date":"*-01-01"},{"from":"2026-08-01","to":"2026-08-14"},{"weekNDay":{"day":7,"month":"*","week":"*"}}]` {
		t.Fatalf("date list after the write %s", got)
	}
	// Dates, times and the device clock as text and date-time.
	if s := read(t, c, pt("device,1234/local-date", pb.WireType_STRING)).(string); len(s) != 10 {
		t.Fatalf("local date %q", s)
	}
	clock := read(t, c, pt("device,1234/@time-sync", pb.WireType_DATETIME)).(string)
	if at, err := time.Parse(time.RFC3339Nano, clock); err != nil || time.Since(at).Abs() > time.Minute {
		t.Fatalf("the device clock %q, %v", clock, err)
	}
}

// Several writes go as one WritePropertyMultiple; the priority array takes the present value at the connection's
// priority, and null relinquishes it.
func TestWritesGoTogether(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, `,"writePriority":10`)
	av, bv := pt("analog-value,1/present-value", pb.WireType_FLOAT32), pt("binary-value,1/present-value", pb.WireType_BOOL)
	desc := pt("analog-value,1/out-of-service", pb.WireType_BOOL)
	for _, st := range writeAll(t, c, []*pb.Item{av, bv, desc}, []any{30.0, true, false}) {
		if !st.Ok {
			t.Fatalf("write %d: %s", st.ItemId, st.Error)
		}
	}
	if c.singleWrite.Load() {
		t.Fatal("the device took WritePropertyMultiple, yet the gateway writes one at a time")
	}
	if v := read(t, c, av); v != 30.0 || read(t, c, bv) != true || read(t, c, desc) != false {
		t.Fatalf("after the writes: %v", v)
	}
	if v := read(t, c, pt("analog-value,1/priority-array[10]", pb.WireType_FLOAT32)); v != 30.0 {
		t.Fatalf("priority 10 holds %v", v)
	}
	if st := writeValue(t, c, av, nil); !st.Ok {
		t.Fatalf("relinquish: %s", st.Error)
	}
	if v := read(t, c, av); v != 21.5 {
		t.Fatalf("relinquished, the present value is %v (want the relinquish default 21.5)", v)
	}
	// A bad write among good ones fails alone.
	st := writeAll(t, c, []*pb.Item{av, pt("analog-value,1/object-type", pb.WireType_UINT32)}, []any{25.0, uint64(3)})
	if !st[0].Ok || st[1].Ok {
		t.Fatalf("a good and a refused write: %+v", st)
	}
	// More writes than one request takes, a refused one in the second request.
	var its []*pb.Item
	var vs []any
	for i := range 20 {
		its, vs = append(its, pt("analog-value,1/out-of-service", pb.WireType_BOOL)), append(vs, i%2 == 0)
	}
	its[18], vs[18] = pt("analog-value,1/object-type", pb.WireType_UINT32), uint64(3)
	for i, st := range writeAll(t, c, its, vs) {
		if st.Ok != (i != 18) {
			t.Fatalf("write %d of 20: %+v", i, st)
		}
	}
	if read(t, c, desc) != false || c.singleWrite.Load() {
		t.Fatal("after twenty writes")
	}
}

// A subscription is change-of-value: the device reports changes, the gateway renews, an array element is polled. The
// device offers SubscribeCOVPropertyMultiple, so all points go in one subscription; without it, object by object.
func TestSubscriptionsAreChangeOfValue(t *testing.T) {
	t.Run("one subscription for every point", func(t *testing.T) { changeOfValue(t, true) })
	t.Run("a subscription per object", func(t *testing.T) { changeOfValue(t, false) })
}

func changeOfValue(t *testing.T, multiple bool) {
	r := startRig(t)
	c := r.dial(t, `,"covLifetimeS":4`)
	c.noCOVMultiple.Store(!multiple)
	var mu sync.Mutex
	got := map[uint32][]any{}
	ai, av := pt("analog-input,1/present-value", pb.WireType_FLOAT32), pt("analog-value,1/present-value", pb.WireType_FLOAT32)
	slot := pt("analog-value,1/priority-array[8]", pb.WireType_FLOAT32)
	flags := pt("analog-input,1/status-flags", pb.WireType_JSON)
	// Its own COV increment: SubscribeCOVProperty (or its property in the multiple subscription).
	inc := pt("analog-input,1/present-value", pb.WireType_FLOAT32)
	inc.OptionsJson = `{"covIncrement":0.5}`
	stop, err := c.Subscribe(ctxT(t), []*pb.Item{ai, av, slot, flags, inc}, 200, func(vs []*pb.Value) {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			x, _ := drv.FromValue(v)
			got[v.ItemId] = append(got[v.ItemId], x)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if multiple && c.noCOVMultiple.Load() {
		t.Fatal("the device offers SubscribeCOVPropertyMultiple, yet the gateway subscribed object by object")
	}
	waitFor := func(id uint32, want any) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			l := got[id]
			mu.Unlock()
			if len(l) > 0 && fmt.Sprint(l[len(l)-1]) == fmt.Sprint(want) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("item %d never reported %v (got %v)", id, want, got[id])
	}
	waitFor(ai.ItemId, 10.0)
	if err := r.ai.SetPresentValue(gobacnet.RealValue(12)); err != nil {
		t.Fatal(err)
	}
	waitFor(ai.ItemId, 12.0)
	waitFor(inc.ItemId, 12.0)
	if st := writeValue(t, c, av, 23.0); !st.Ok {
		t.Fatal(st.Error)
	}
	waitFor(av.ItemId, 23.0)
	waitFor(slot.ItemId, 23.0) // polled
	// Past the lifetime: renewed, still reporting.
	time.Sleep(5 * time.Second)
	if err := r.ai.SetPresentValue(gobacnet.RealValue(14)); err != nil {
		t.Fatal(err)
	}
	waitFor(ai.ItemId, 14.0)
	select {
	case err := <-c.Failed():
		t.Fatalf("the connection failed: %v", err)
	default:
	}
}

// The device's alarms: the gateway, a recipient of notification class 1, gets the event, sees it in the summaries
// and acknowledges it.
func TestAlarmsAndEvents(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, `,"notificationClasses":"1"`)
	recipients := read(t, c, pt("notification-class,1/recipient-list", pb.WireType_JSON)).([]any)
	if len(recipients) != 1 || recipients[0].(map[string]any)["process"] != float64(gatewayProcess) {
		t.Fatalf("recipients %v", recipients)
	}
	var mu sync.Mutex
	var events []any
	ev, devEv := pt("analog-input,1/@events", pb.WireType_JSON), pt("device,1234/@events", pb.WireType_JSON)
	stop, err := c.Subscribe(ctxT(t), []*pb.Item{ev, devEv}, 500, func(vs []*pb.Value) {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			if x, _ := drv.FromValue(v); x != nil {
				events = append(events, x)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := r.ai.SetPresentValue(gobacnet.RealValue(60)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no event notification reached the gateway (%v)", events)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	e := events[0].(map[string]any)
	mu.Unlock()
	if e["object"] != "analog-input,1" || e["to"] != "high-limit" {
		t.Fatalf("event %v", e)
	}
	if got := jsonText(t, read(t, c, pt("device,1234/@alarm-summary", pb.WireType_JSON))); !strings.Contains(got, `"object":"analog-input,1","state":"high-limit"`) {
		t.Fatalf("alarm summary %s", got)
	}
	if got := jsonText(t, read(t, c, pt("device,1234/@event-information", pb.WireType_JSON))); !strings.Contains(got, `"object":"analog-input,1"`) {
		t.Fatalf("event information %s", got)
	}
	if got := jsonText(t, read(t, c, pt("device,1234/@enrollment-summary", pb.WireType_JSON))); !strings.Contains(got, `"object":"analog-input,1"`) {
		t.Fatalf("enrollment summary %s", got)
	}
	ack := pt("analog-input,1/@acknowledge", pb.WireType_JSON)
	if got := jsonText(t, read(t, c, ack)); got != `{"toFault":true,"toNormal":true,"toOffnormal":false}` {
		t.Fatalf("acked transitions before %s", got)
	}
	if st := writeValue(t, c, ack, "high-limit"); !st.Ok {
		t.Fatalf("acknowledge: %s", st.Error)
	}
	if got := jsonText(t, read(t, c, ack)); got != `{"toFault":true,"toNormal":true,"toOffnormal":true}` {
		t.Fatalf("acked transitions after %s", got)
	}
	// Closing takes the gateway off the recipient list again.
	_ = c.Close()
	c2 := r.dial(t, "")
	if got := read(t, c2, pt("notification-class,1/recipient-list", pb.WireType_JSON)).([]any); len(got) != 0 {
		t.Fatalf("recipients after close %v", got)
	}
	// A list edit adds an element, and another takes it out.
	add := pt("notification-class,1/recipient-list", pb.WireType_JSON)
	add.OptionsJson = `{"listWrite":"add"}`
	var dest map[string]any
	_ = json.Unmarshal([]byte(`{"device":"device,77","process":5}`), &dest)
	if st := writeValue(t, c2, add, dest); !st.Ok {
		t.Fatalf("add: %s", st.Error)
	}
	if got := jsonText(t, read(t, c2, pt("notification-class,1/recipient-list", pb.WireType_JSON))); !strings.Contains(got, `"device":"device,77"`) {
		t.Fatalf("after add %s", got)
	}
	add.OptionsJson = `{"listWrite":"remove"}`
	if st := writeValue(t, c2, add, dest); !st.Ok {
		t.Fatalf("remove: %s", st.Error)
	}
	if got := read(t, c2, pt("notification-class,1/recipient-list", pb.WireType_JSON)).([]any); len(got) != 0 {
		t.Fatalf("after remove %v", got)
	}
}

// The device services a point stands for.
func TestServicePoints(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, `,"deviceManagement":true`)
	ctx := ctxT(t)
	// Objects come and go.
	if read(t, c, pt("analog-value,7/@exists", pb.WireType_BOOL)) != false || read(t, c, pt("analog-value,1/@exists", pb.WireType_BOOL)) != true {
		t.Fatal("@exists")
	}
	exists := pt("analog-value,7/@exists", pb.WireType_BOOL)
	if st := writeValue(t, c, exists, true); !st.Ok || read(t, c, exists) != true {
		t.Fatalf("create: %s", st.Error)
	}
	var props map[string]any
	_ = json.Unmarshal([]byte(`{"type":"analog-value","properties":{"object-name":"AV-new"}}`), &props)
	create := pt("device,1234/@create-object", pb.WireType_STRING)
	if st := writeValue(t, c, create, props); !st.Ok {
		t.Fatalf("create by type: %s", st.Error)
	}
	made := read(t, c, create).(string)
	if read(t, c, pt(made+"/object-name", pb.WireType_STRING)) != "AV-new" {
		t.Fatalf("created %s", made)
	}
	if st := writeValue(t, c, exists, false); !st.Ok || read(t, c, exists) != false {
		t.Fatalf("delete: %s", st.Error)
	}
	// The clock, the device's management, messages.
	for _, a := range []string{"device,1234/@time-sync", "device,1234/@utc-time-sync"} {
		if st := writeValue(t, c, pt(a, pb.WireType_DATETIME), "2026-11-19T08:30:00Z"); !st.Ok {
			t.Fatalf("%s: %s", a, st.Error)
		}
	}
	if st := writeValue(t, c, pt("device,1234/@reinitialize", pb.WireType_STRING), "warmstart"); !st.Ok {
		t.Fatalf("reinitialize: %s", st.Error)
	}
	if st := writeValue(t, c, pt("device,1234/@communication-control", pb.WireType_STRING), "enable"); !st.Ok {
		t.Fatalf("communication control: %s", st.Error)
	}
	if st := writeValue(t, c, pt("device,1234/@text-message", pb.WireType_STRING), "filter change due"); !st.Ok {
		t.Fatalf("text message: %s", st.Error)
	}
	var pt1, wg map[string]any
	_ = json.Unmarshal([]byte(`{"vendorId":999,"service":3,"parameters":[{"unsigned":1}]}`), &pt1)
	if st := writeValue(t, c, pt("device,1234/@private-transfer", pb.WireType_JSON), pt1); !st.Ok {
		t.Fatalf("private transfer: %s", st.Error)
	}
	_ = json.Unmarshal([]byte(`{"group":5,"priority":8,"changes":[{"channel":1,"value":21.5}]}`), &wg)
	if st := writeValue(t, c, pt("device,1234/@write-group", pb.WireType_JSON), wg); !st.Ok {
		t.Fatalf("write group: %s", st.Error)
	}
	deadline := time.Now().Add(3 * time.Second)
	want := []string{"time-sync utc=false 2026-11-19", "time-sync utc=true 2026-11-19 08:30:00.00", "reinitialize 1", `text-message "filter change due" confirmed=true`,
		"private-transfer 999/3 confirmed=true params=1", "write-group 5"}
	for {
		h, missing := r.hooks(), ""
		for _, w := range want {
			if !strings.Contains(h, w) {
				missing = w
			}
		}
		if missing == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the device never saw %q (saw %s)", missing, h)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if read(t, c, pt("device,1234/@reinitialize", pb.WireType_STRING)) != "warmstart" {
		t.Fatal("a command point reads back what was sent")
	}
	// Without device management, the gateway does not reinitialize.
	plain := r.dial(t, "")
	if st := writeValue(t, plain, pt("device,1234/@reinitialize", pb.WireType_STRING), "coldstart"); st.Ok {
		t.Fatal("reinitialized with device management off")
	}
	// Files.
	file := pt("file,1/@contents", pb.WireType_STRING)
	if read(t, c, file) != "hello" {
		t.Fatal("stream file")
	}
	if st := writeValue(t, c, file, "configuration v2"); !st.Ok || read(t, c, file) != "configuration v2" {
		t.Fatalf("stream file write: %s", st.Error)
	}
	recs := pt("file,2/@contents", pb.WireType_JSON)
	if got := jsonText(t, read(t, c, recs)); got != `["0102","03"]` {
		t.Fatalf("record file %s", got)
	}
	if st := writeValue(t, c, recs, []any{"aa", "bbcc"}); !st.Ok {
		t.Fatalf("record file write: %s", st.Error)
	}
	if got := jsonText(t, read(t, c, recs)); got != `["aa","bbcc"]` {
		t.Fatalf("record file after write %s", got)
	}
	// A trend log's newest records.
	base := time.Now().Add(-time.Minute)
	for i := range 60 {
		if err := r.tl.Log(base.Add(time.Duration(i)*time.Second), gobacnet.RealValue(float32(i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	for n, first := range map[uint32]float64{3: 57, 55: 5} { // 55 records: more than one request's page
		last := pt("trend-log,1/log-buffer", pb.WireType_JSON)
		last.Count = n
		got := read(t, c, last).([]any)
		if len(got) != int(n) || got[0].(map[string]any)["value"] != first || got[n-1].(map[string]any)["value"] != 59.0 {
			t.Fatalf("newest %d records %v", n, got)
		}
	}
	if v := read(t, c, pt("trend-log,1/log-buffer", pb.WireType_JSON)).(map[string]any)["value"]; v != 59.0 {
		t.Fatalf("newest record %v", v)
	}
	// The BBMD's tables.
	if got := jsonText(t, read(t, c, pt("device,1234/@bdt", pb.WireType_JSON))); got != fmt.Sprintf(`[{"address":"127.0.0.1:%d","mask":"255.255.255.255"}]`, r.port) {
		t.Fatalf("bdt %s", got)
	}
	if got := read(t, c, pt("device,1234/@fdt", pb.WireType_JSON)).([]any); len(got) != 0 {
		t.Fatalf("fdt %v", got)
	}
	_ = ctx
}

// Browse walks objects, their properties and structured views.
func TestBrowseObjectsPropertiesAndViews(t *testing.T) {
	r := startRig(t)
	c := r.dial(t, "")
	var nodes []*pb.BrowseNode
	collect := func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil }
	if err := c.Browse(ctxT(t), &pb.BrowseRequest{}, collect); err != nil {
		t.Fatal(err)
	}
	byAddr := map[string]*pb.BrowseNode{}
	for _, n := range nodes {
		byAddr[n.Address] = n
	}
	if n := byAddr["analog-value,1/present-value"]; n == nil || n.Name != "AV1" || !n.Writable || n.WireType != pb.WireType_FLOAT32 {
		t.Fatalf("AV1: %+v", n)
	}
	if n := byAddr["structured-view,1"]; n == nil || !n.HasChildren || n.Name != "Plant" {
		t.Fatalf("the view: %+v", n)
	}
	if n := byAddr["schedule,1"]; n == nil || !n.HasChildren {
		t.Fatalf("the schedule: %+v", n)
	}
	nodes = nil
	if err := c.Browse(ctxT(t), &pb.BrowseRequest{From: "structured-view,1"}, collect); err != nil {
		t.Fatal(err)
	}
	if len(nodes) == 0 || nodes[0].Address != "analog-value,1/present-value" {
		t.Fatalf("the view's members: %v", nodes)
	}
	nodes = nil
	if err := c.Browse(ctxT(t), &pb.BrowseRequest{From: "schedule,1"}, collect); err != nil {
		t.Fatal(err)
	}
	props := map[string]pb.WireType{}
	for _, n := range nodes {
		props[n.Address] = n.WireType
	}
	if props["schedule,1/weekly-schedule"] != pb.WireType_JSON || props["schedule,1/object-name"] != pb.WireType_STRING || props["schedule,1/present-value"] != pb.WireType_FLOAT32 {
		t.Fatalf("the schedule's properties: %v", props)
	}
	nodes = nil
	if err := c.Browse(ctxT(t), &pb.BrowseRequest{From: "device,1234"}, collect); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range nodes {
		found = found || n.Address == "device,1234/@alarm-summary"
	}
	if !found {
		t.Fatal("the device's service points are not offered")
	}
}

func TestNumbersRoundTripTypedJSON(t *testing.T) {
	for _, v := range []gobacnet.ApplicationValue{
		gobacnet.UnsignedValue(5), gobacnet.SignedValue(-2), gobacnet.DoubleValue(1.5), gobacnet.EnumValue(3), gobacnet.RealValue(2.5),
		{Kind: gobacnet.ValueConstructed, Elements: []gobacnet.Element{{Context: true, TagNumber: 0, Value: gobacnet.UnsignedValue(1)}, {Value: gobacnet.BoolValue(true)}}},
	} {
		b, _ := json.Marshal(typedOf(v))
		var x any
		_ = json.Unmarshal(b, &x)
		got, err := valueFromTyped(x)
		if err != nil || !reflect.DeepEqual(typedOf(got), typedOf(v)) && string(must(json.Marshal(typedOf(got)))) != string(b) {
			t.Fatalf("%s: %+v, %v", b, got, err)
		}
	}
}

// A trend log's records by time window and by sequence number; read as a value, its newest record at the record's
// time; backfilled, a reconnect reports every record logged meanwhile, each at its own time.
func TestTrendLogWindowsAndBackfill(t *testing.T) {
	r := startRig(t)
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	for i := range 60 {
		if err := r.tl.Log(at(i), gobacnet.RealValue(float32(i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	c := r.dial(t, "")
	values := func(recs []any) []float64 {
		var out []float64
		for _, x := range recs {
			out = append(out, x.(map[string]any)["value"].(float64))
		}
		return out
	}
	byTime := pt("trend-log,1/log-buffer", pb.WireType_JSON)
	byTime.OptionsJson = fmt.Sprintf(`{"since":%q,"until":%q}`, at(10).Format(time.RFC3339), at(19).Format(time.RFC3339))
	if got := values(read(t, c, byTime).([]any)); len(got) != 10 || got[0] != 10 || got[9] != 19 {
		t.Fatalf("records from minute 10 to 19: %v", got)
	}
	long := pt("trend-log,1/log-buffer", pb.WireType_JSON) // more than one request's records, to the newest
	long.OptionsJson = fmt.Sprintf(`{"since":%q}`, at(2).Format(time.RFC3339))
	if got := values(read(t, c, long).([]any)); len(got) != 58 || got[0] != 2 || got[57] != 59 {
		t.Fatalf("records from minute 2: %d, %v", len(got), got)
	}
	recent := pt("trend-log,1/log-buffer", pb.WireType_JSON)
	recent.OptionsJson = `{"since":"10m"}`
	if got := read(t, c, recent).([]any); len(got) != 0 {
		t.Fatalf("nothing was logged in the last 10 minutes: %v", got)
	}
	bySeq := pt("trend-log,1/log-buffer", pb.WireType_JSON)
	bySeq.OptionsJson = `{"fromSequence":41,"toSequence":45}`
	if got := values(read(t, c, bySeq).([]any)); len(got) != 5 || got[0] != 40 || got[4] != 44 {
		t.Fatalf("records 41 to 45: %v", got)
	}
	asValue := pt("trend-log,1/log-buffer", pb.WireType_FLOAT32)
	vals, err := c.Read(ctxT(t), []*pb.Item{asValue})
	if err != nil || vals[0].GetD() != 59 || vals[0].GetSourceTsMs() != at(59).UnixMilli() {
		t.Fatalf("the newest record as a value: %+v, %v", vals, err)
	}

	backfill := pt("trend-log,1/log-buffer", pb.WireType_FLOAT32)
	backfill.OptionsJson = `{"backfill":true}`
	subscribe := func(c *conn) (func() []*pb.Value, func()) {
		var mu sync.Mutex
		var got []*pb.Value
		stop, err := c.Subscribe(ctxT(t), []*pb.Item{backfill}, 100, func(vs []*pb.Value) {
			mu.Lock()
			got = append(got, vs...)
			mu.Unlock()
		})
		if err != nil {
			t.Fatal(err)
		}
		return func() []*pb.Value { mu.Lock(); defer mu.Unlock(); return append([]*pb.Value(nil), got...) }, stop
	}
	reported, stop := subscribe(c)
	time.Sleep(300 * time.Millisecond)
	if got := reported(); len(got) != 1 || got[0].GetD() != 59 {
		t.Fatalf("a first subscription reports the newest record only: %v", got)
	}
	// The gateway loses the device; meanwhile it logs five more records.
	stop()
	_ = c.Close()
	for i := 60; i < 65; i++ {
		if err := r.tl.Log(at(i), gobacnet.RealValue(float32(i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	c2 := r.dial(t, "")
	reported, stop = subscribe(c2)
	defer stop()
	time.Sleep(300 * time.Millisecond)
	got := reported()
	if len(got) != 5 {
		t.Fatalf("after the reconnect, the five records logged meanwhile: %v", got)
	}
	for k, v := range got {
		if v.GetD() != float64(60+k) || v.GetSourceTsMs() != at(60+k).UnixMilli() {
			t.Fatalf("record %d: %v at %d (want %d at %d)", k, v.GetD(), v.GetSourceTsMs(), 60+k, at(60+k).UnixMilli())
		}
	}
}
