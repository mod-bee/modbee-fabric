// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// These tests serve a config from a fake gateway-core and drive the device with go-bacnet's client over UDP on
// loopback: reads, discovery, writes through core's write path, priorities, COV, quality, intrinsic reporting and its
// recipients, trend logs, views, device management and the BBMD.

// fakeCore is gateway-core's side of the server: its internal API under /api/v1/bacnet-server/internal.
type fakeCore struct {
	mu         sync.Mutex
	cfg        Config
	values     map[string]northbound.Value
	writes     []map[string]any
	refuse     map[string]map[string]any // tag id → the refusal core answers
	status     *Status
	recipients []map[string]any
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(northbound.Header) != "tok" {
		http.Error(w, `{"message":"no"}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1/bacnet-server/internal") {
	case "GET /config":
		reply(f.cfg)
	case "GET /values":
		vals := []northbound.Value{}
		for _, v := range f.values {
			vals = append(vals, v)
		}
		reply(map[string]any{"version": f.cfg.Version, "values": vals})
	case "POST /write":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		f.writes = append(f.writes, req)
		if no, ok := f.refuse[req["tagId"].(string)]; ok {
			reply(no)
			return
		}
		id := req["tagId"].(string)
		f.values[id] = northbound.Value{ID: id, V: req["value"], Q: 192}
		reply(map[string]any{"ok": true, "value": req["value"], "quality": 192})
	case "POST /status":
		var st Status
		_ = json.Unmarshal(body, &st)
		f.status = &st
		w.WriteHeader(http.StatusNoContent)
	case "POST /recipients":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		f.recipients = append(f.recipients, req)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}
}

func (f *fakeCore) takeWrites() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

func (f *fakeCore) live() []northbound.Value {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []northbound.Value{}
	for _, v := range f.values {
		out = append(out, v)
	}
	return out
}

func f64(x float64) *float64 { return &x }

// plant is the config the tests serve.
func plant() Config {
	return Config{
		Version:      1,
		Device:       Device{Instance: 7001, VendorID: 555, Name: "Plant gateway", Location: "Plant room"},
		Notification: Notification{Priorities: [3]uint8{10, 20, 30}, AckRequired: []string{"offnormal"}},
		Points: []Point{
			{TagID: "temp", Path: "AHU 1/temp", DataType: "float", ObjectType: "analog-value", Instance: 1, Writable: true, Units: 62, COVIncrement: 0.5},
			{TagID: "setpoint", Path: "AHU 1/setpoint", DataType: "float", ObjectType: "analog-value", Instance: 2, Writable: true, Commandable: true, Units: 62},
			{TagID: "level", Path: "AHU 1/level", DataType: "float", ObjectType: "analog-input", Instance: 1, Units: 98,
				Events: &Events{NotifyType: "alarm", HighLimit: f64(80), LowLimit: f64(10), Deadband: 1}, TrendLog: &TrendLog{Instance: 1, Interval: 1, BufferSize: 10}},
			{TagID: "run", Path: "AHU 1/run", DataType: "bool", ObjectType: "binary-output", Instance: 1, Writable: true, ActiveText: "On", InactiveText: "Off"},
			{TagID: "mode", Path: "AHU 1/mode", DataType: "int", ObjectType: "multi-state-value", Instance: 1, Writable: true, States: 3, StateText: []string{"Off", "Low", "High"}},
			{TagID: "count", Path: "AHU 1/count", DataType: "int", ObjectType: "analog-value", Instance: 3, Writable: true},
			{TagID: "name", Path: "Site/name", DataType: "string", ObjectType: "characterstring-value", Instance: 1, Writable: true},
			{TagID: "doc", Path: "Site/doc", DataType: "json", ObjectType: "characterstring-value", Instance: 2},
			{TagID: "delta", Path: "Site/delta", DataType: "int", ObjectType: "integer-value", Instance: 1},
			{TagID: "hours", Path: "hours", DataType: "int", ObjectType: "positive-integer-value", Instance: 1},
		},
	}
}

func plantValues() map[string]northbound.Value {
	vals := map[string]northbound.Value{}
	for id, v := range map[string]any{
		"temp": 21.5, "setpoint": 20.0, "level": 50.0, "run": true, "mode": 2.0, "count": 4.0, "name": "North site",
		"doc": map[string]any{"a": 1.0}, "delta": -3.0, "hours": 1200.0,
	} {
		vals[id] = northbound.Value{ID: id, V: v, Q: 192}
	}
	return vals
}

type rig struct {
	core   *fakeCore
	srv    *Server
	cli    *client.Client
	target client.Target
	events chan client.EventNotificationDelivery
	logs   *logBook
}

type logBook struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBook) logf(format string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
	l.mu.Unlock()
}

func (l *logBook) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.lines {
		if strings.Contains(x, s) {
			return true
		}
	}
	return false
}

// loopback opens the server's socket on 127.0.0.1 at a port of its own.
func loopback() (bip.Transport, error) {
	return bip.ListenUDP(bip.UDPConfig{LocalAddr: "127.0.0.1:0"})
}

func newRig(t *testing.T, cfg Config) *rig {
	t.Helper()
	f := &fakeCore{cfg: cfg, values: plantValues(), refuse: map[string]map[string]any{}}
	hs := httptest.NewServer(f)
	t.Cleanup(hs.Close)
	r := &rig{core: f, events: make(chan client.EventNotificationDelivery, 16), logs: &logBook{}}
	core := &northbound.Core{URL: hs.URL, Token: "tok", Name: "bacnet-server", HTTP: hs.Client()}
	r.srv = New(core, 0, "", "test", r.logs.logf)
	r.srv.listen = loopback
	r.srv.SetValues(f.live()) // as Run does: the values before the objects, so none starts as a fault
	if err := r.srv.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.srv.Close)
	cli, err := client.New(client.WithLocalAddr("127.0.0.1:0"), client.WithTransactionOptions(2*time.Second, 1, 2*time.Second),
		client.WithDeviceManagementEnabled(client.DeviceManagementConfirm),
		client.WithEventNotificationHandler(func(d client.EventNotificationDelivery) { r.events <- d }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	r.cli, r.target = cli, client.Target{Endpoint: r.srv.Local()}
	return r
}

func oid(t bacnet.ObjectType, n uint32) bacnet.ObjectIdentifier {
	return bacnet.ObjectIdentifier{Type: t, Instance: n}
}

var (
	temp     = oid(bacnet.ObjectTypeAnalogValue, 1)
	setpoint = oid(bacnet.ObjectTypeAnalogValue, 2)
	count    = oid(bacnet.ObjectTypeAnalogValue, 3)
	level    = oid(bacnet.ObjectTypeAnalogInput, 1)
	run      = oid(bacnet.ObjectTypeBinaryOutput, 1)
	mode     = oid(bacnet.ObjectTypeMultiStateValue, 1)
	name     = oid(bacnet.ObjectTypeCharacterStringValue, 1)
	doc      = oid(bacnet.ObjectTypeCharacterStringValue, 2)
	delta    = oid(bacnet.ObjectTypeIntegerValue, 1)
	hours    = oid(bacnet.ObjectTypePositiveIntegerValue, 1)
	device   = oid(bacnet.ObjectTypeDevice, 7001)
)

func prop(p bacnet.PropertyIdentifier) bacnet.PropertyReference {
	return bacnet.PropertyReference{Identifier: p}
}

func (r *rig) read(t *testing.T, o bacnet.ObjectIdentifier, p bacnet.PropertyIdentifier) bacnet.ApplicationValue {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := r.cli.ReadProperty(ctx, r.target, o, prop(p))
	if err != nil {
		t.Fatalf("read %v %v: %v", o, p, err)
	}
	return v
}

func (r *rig) write(o bacnet.ObjectIdentifier, p bacnet.PropertyIdentifier, v bacnet.ApplicationValue, priority uint8) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pr *uint8
	if priority != 0 {
		pr = &priority
	}
	return r.cli.WriteProperty(ctx, r.target, o, prop(p), v, pr)
}

func bit(v bacnet.ApplicationValue, i int) bool {
	b := v.BitString
	return i/8 < len(b.Bytes) && b.Bytes[i/8]&(0x80>>(i%8)) != 0
}

// errorCode is the BACnet error a request was answered with.
func errorCode(err error) (uint16, uint16) {
	var e *bacnet.ErrorResponse
	if errors.As(err, &e) {
		return e.Class, e.Code
	}
	return 0xFFFF, 0xFFFF
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServer_ObjectsReadsAndDiscovery(t *testing.T) {
	r := newRig(t, plant())
	if got := r.read(t, device, bacnet.PropertyObjectName); got.Character.Value != "Plant gateway" {
		t.Fatalf("device name %+v", got)
	}
	if got := r.read(t, device, bacnet.PropertyVendorIdentifier); got.Unsigned != 555 {
		t.Fatalf("vendor identifier %+v", got)
	}
	if got := r.read(t, device, bacnet.PropertyLocation); got.Character.Value != "Plant room" {
		t.Fatalf("location %+v", got)
	}
	list := r.read(t, device, bacnet.PropertyObjectList)
	if len(list.Elements) != 1+1+10+1 { // device, notification class, the points, the trend log
		t.Fatalf("object list has %d objects", len(list.Elements))
	}
	checks := []struct {
		o    bacnet.ObjectIdentifier
		want bacnet.ApplicationValue
	}{
		{temp, bacnet.RealValue(21.5)}, {setpoint, bacnet.RealValue(20)}, {level, bacnet.RealValue(50)}, {run, bacnet.EnumValue(1)},
		{mode, bacnet.UnsignedValue(2)}, {count, bacnet.RealValue(4)}, {name, object.CharString("North site")}, {doc, object.CharString(`{"a":1}`)},
		{delta, bacnet.SignedValue(-3)}, {hours, bacnet.UnsignedValue(1200)},
	}
	for _, c := range checks {
		if got := r.read(t, c.o, bacnet.PropertyPresentValue); !same(got, c.want) {
			t.Errorf("%v present value %+v, want %+v", c.o, got, c.want)
		}
		if got := r.read(t, c.o, bacnet.PropertyReliability); got.Enumerated != reliable {
			t.Errorf("%v reliability %d", c.o, got.Enumerated)
		}
	}
	if got := r.read(t, temp, bacnet.PropertyObjectName); got.Character.Value != "AHU 1/temp" {
		t.Fatalf("object name %+v", got)
	}
	if got := r.read(t, temp, bacnet.PropertyUnits); got.Enumerated != 62 {
		t.Fatalf("units %+v", got)
	}
	if got := r.read(t, mode, bacnet.PropertyStateText); len(got.Elements) != 3 || got.Elements[2].Value.Character.Value != "High" {
		t.Fatalf("state text %+v", got)
	}
	// ReadPropertyMultiple ALL of a point.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := r.cli.ReadPropertyMultiple(ctx, r.target, []service.ReadAccessSpecification{{Object: setpoint, Properties: []bacnet.PropertyReference{prop(bacnet.PropertyAll)}}})
	if err != nil || len(res) != 1 || len(res[0].Properties) < 10 {
		t.Fatalf("RPM ALL %v %+v", err, res)
	}
	// Who-Is and Who-Has, answered to the asker.
	if err := r.cli.SendWhoIs(ctx, r.srv.Local(), false, client.DiscoveryOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "I-Am", func() bool {
		for _, d := range r.cli.Devices() {
			if d.Instance == 7001 {
				return true
			}
		}
		return false
	})
	n := bacnet.CharacterString{Value: "AHU 1/run"}
	if err := r.cli.SendWhoHas(ctx, r.srv.Local(), false, client.WhoHasOptions{Name: &n}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "I-Have", func() bool {
		for _, o := range r.cli.Objects() {
			if o.Object == run && o.DeviceInstance == 7001 {
				return true
			}
		}
		return false
	})
}

func TestServer_QualityIsReliability(t *testing.T) {
	r := newRig(t, plant())
	r.srv.SetValues([]northbound.Value{{ID: "temp", V: 22.0, Q: 522}, {ID: "name", V: "x", Q: 512}, {ID: "mode", V: 7.0, Q: 192}})
	if got := r.read(t, temp, bacnet.PropertyReliability); got.Enumerated != communicationFailure {
		t.Fatalf("not connected: reliability %d", got.Enumerated)
	}
	if got := r.read(t, temp, bacnet.PropertyStatusFlags); !bit(got, 1) {
		t.Fatalf("not connected: Status_Flags %+v", got)
	}
	// A CharacterString Value marks its fault too.
	if got := r.read(t, name, bacnet.PropertyReliability); got.Enumerated != unreliableOther {
		t.Fatalf("bad text: reliability %d", got.Enumerated)
	}
	if got := r.read(t, name, bacnet.PropertyStatusFlags); !bit(got, 1) {
		t.Fatalf("bad text: Status_Flags %+v", got)
	}
	// A state the object does not have: over-range, the present value kept.
	if got := r.read(t, mode, bacnet.PropertyReliability); got.Enumerated != overRange {
		t.Fatalf("state 7 of 3: reliability %d", got.Enumerated)
	}
	if got := r.read(t, mode, bacnet.PropertyPresentValue); got.Unsigned != 2 {
		t.Fatalf("state 7 of 3: present value %+v", got)
	}
	// Core silent: every object a communication failure; back: as its quality says.
	r.srv.SetStale()
	if got := r.read(t, hours, bacnet.PropertyReliability); got.Enumerated != communicationFailure {
		t.Fatalf("stale: reliability %d", got.Enumerated)
	}
	r.srv.SetValues(r.core.live())
	if got := r.read(t, hours, bacnet.PropertyReliability); got.Enumerated != reliable {
		t.Fatalf("back: reliability %d", got.Enumerated)
	}
}

func TestServer_WritesGoThroughCore(t *testing.T) {
	r := newRig(t, plant())
	client := r.cli.LocalEndpoint().String()
	if err := r.write(temp, bacnet.PropertyPresentValue, bacnet.RealValue(23.5), 0); err != nil {
		t.Fatal(err)
	}
	if w := r.core.takeWrites(); len(w) != 1 || w[0]["tagId"] != "temp" || w[0]["value"] != 23.5 || w[0]["client"] != client {
		t.Fatalf("writes %+v (client %s)", w, client)
	}
	if got := r.read(t, temp, bacnet.PropertyPresentValue); got.Real != 23.5 {
		t.Fatalf("after the write %+v", got)
	}
	// Each type as its tag takes it.
	if err := r.write(run, bacnet.PropertyPresentValue, bacnet.EnumValue(0), 8); err != nil {
		t.Fatal(err)
	}
	if err := r.write(mode, bacnet.PropertyPresentValue, bacnet.UnsignedValue(3), 0); err != nil {
		t.Fatal(err)
	}
	if err := r.write(name, bacnet.PropertyPresentValue, object.CharString("South site"), 0); err != nil {
		t.Fatal(err)
	}
	w := r.core.takeWrites()
	if len(w) != 3 || w[0]["value"] != false || w[1]["value"] != 3.0 || w[2]["value"] != "South site" {
		t.Fatalf("typed writes %+v", w)
	}
	// Refused before core: not writable, another property, a fraction for an int tag, a state out of range, a wrong type.
	for _, c := range []struct {
		o          bacnet.ObjectIdentifier
		p          bacnet.PropertyIdentifier
		v          bacnet.ApplicationValue
		class, err uint16
	}{
		{level, bacnet.PropertyPresentValue, bacnet.RealValue(1), bacnet.ErrorClassProperty, bacnet.ErrorCodeWriteAccessDenied},
		{doc, bacnet.PropertyPresentValue, object.CharString("{}"), bacnet.ErrorClassProperty, bacnet.ErrorCodeWriteAccessDenied},
		{temp, bacnet.PropertyOutOfService, bacnet.BoolValue(true), bacnet.ErrorClassProperty, bacnet.ErrorCodeWriteAccessDenied},
		{temp, bacnet.PropertyObjectName, object.CharString("x"), bacnet.ErrorClassProperty, bacnet.ErrorCodeWriteAccessDenied},
		{count, bacnet.PropertyPresentValue, bacnet.RealValue(2.5), bacnet.ErrorClassProperty, bacnet.ErrorCodeValueOutOfRange},
		{mode, bacnet.PropertyPresentValue, bacnet.UnsignedValue(4), bacnet.ErrorClassProperty, bacnet.ErrorCodeValueOutOfRange},
		{temp, bacnet.PropertyPresentValue, bacnet.UnsignedValue(4), bacnet.ErrorClassProperty, bacnet.ErrorCodeInvalidDataType},
	} {
		cl, code := errorCode(r.write(c.o, c.p, c.v, 0))
		if cl != c.class || code != c.err {
			t.Errorf("write %v %v: error %d/%d, want %d/%d", c.o, c.p, cl, code, c.class, c.err)
		}
	}
	if w := r.core.takeWrites(); len(w) != 0 {
		t.Fatalf("refused writes reached core: %+v", w)
	}
	// Refused by core: its BACnet error, the object unchanged.
	r.core.mu.Lock()
	r.core.refuse["temp"] = map[string]any{"ok": false, "errorClass": 2, "errorCode": 37, "error": "above the write limit"}
	r.core.mu.Unlock()
	cl, code := errorCode(r.write(temp, bacnet.PropertyPresentValue, bacnet.RealValue(99), 0))
	if cl != bacnet.ErrorClassProperty || code != bacnet.ErrorCodeValueOutOfRange {
		t.Fatalf("refused by core: %d/%d", cl, code)
	}
	if got := r.read(t, temp, bacnet.PropertyPresentValue); got.Real != 23.5 {
		t.Fatalf("refused write applied: %+v", got)
	}
	if st := r.srv.Status(context.Background()); st.Refused < 8 || st.LastError == nil || !strings.Contains(st.LastError.Message, "above the write limit") {
		t.Fatalf("status %+v", st)
	}
}

func TestServer_PriorityArray(t *testing.T) {
	r := newRig(t, plant())
	// Priority 8 commands the setpoint: core writes 30.
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.RealValue(30), 8); err != nil {
		t.Fatal(err)
	}
	r.srv.SetValues(r.core.live())
	// Priority 10 is below 8: the present value stays, nothing is written.
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.RealValue(40), 10); err != nil {
		t.Fatal(err)
	}
	if got := r.read(t, setpoint, bacnet.PropertyPresentValue); got.Real != 30 {
		t.Fatalf("present value %+v", got)
	}
	// Relinquishing 8 leaves 10's value, which core writes.
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.NullValue(), 8); err != nil {
		t.Fatal(err)
	}
	r.srv.SetValues(r.core.live())
	if got := r.read(t, setpoint, bacnet.PropertyCurrentCommandPriority); got.Unsigned != 10 {
		t.Fatalf("current command priority %+v", got)
	}
	// Relinquishing the last: the relinquish default is the tag's live value (40): nothing to write.
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.NullValue(), 10); err != nil {
		t.Fatal(err)
	}
	w := r.core.takeWrites()
	if len(w) != 2 || w[0]["value"] != 30.0 || w[1]["value"] != 40.0 {
		t.Fatalf("writes %+v", w)
	}
	if got := r.read(t, setpoint, bacnet.PropertyPresentValue); got.Real != 40 {
		t.Fatalf("relinquished: %+v", got)
	}
	// An output is commandable: its priority array is there.
	if got := r.read(t, run, bacnet.PropertyPriorityArray); len(got.Elements) != 16 {
		t.Fatalf("output priority array %+v", got)
	}
}

func TestServer_COVAndConfigChange(t *testing.T) {
	r := newRig(t, plant())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sub, err := r.cli.SubscribeCOV(ctx, r.target, hours, client.COVOptions{Lifetime: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	next := func(want uint64) {
		t.Helper()
		for {
			select {
			case ev := <-sub.Events():
				if n := ev.Notification; n != nil && len(n.Values) > 0 && n.Values[0].Value.Unsigned == want {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no notification of %d", want)
			}
		}
	}
	next(1200) // the subscription's first notification
	r.srv.SetValues([]northbound.Value{{ID: "hours", V: 1201.0, Q: 192}})
	next(1201)
	// A new config: one row changed, one removed, one added; the subscribed object keeps its subscription.
	cfg := plant()
	cfg.Version = 2
	cfg.Points[0].Units = 64
	cfg.Points = append(cfg.Points[:5], cfg.Points[6:]...)
	cfg.Points = append(cfg.Points, Point{TagID: "extra", Path: "AHU 1/extra", DataType: "bool", ObjectType: "binary-input", Instance: 9})
	rev := r.read(t, device, bacnet.PropertyDatabaseRevision).Unsigned
	if err := r.srv.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	if got := r.read(t, temp, bacnet.PropertyUnits); got.Enumerated != 64 {
		t.Fatalf("changed row: units %+v", got)
	}
	if _, err := r.cli.ReadProperty(ctx, r.target, count, prop(bacnet.PropertyPresentValue)); err == nil {
		t.Fatal("removed row still served")
	}
	if got := r.read(t, oid(bacnet.ObjectTypeBinaryInput, 9), bacnet.PropertyReliability); got.Enumerated != communicationFailure {
		t.Fatalf("new row with no value yet: reliability %d", got.Enumerated)
	}
	if got := r.read(t, device, bacnet.PropertyDatabaseRevision).Unsigned; got == rev {
		t.Fatal("Database_Revision did not move")
	}
	r.srv.SetValues([]northbound.Value{{ID: "hours", V: 1202.0, Q: 192}})
	next(1202)
	if st := r.srv.Status(ctx); st.COVSubscriptions != 1 {
		t.Fatalf("COV subscriptions %d", st.COVSubscriptions)
	}
}

func TestServer_IntrinsicReportingAndRecipients(t *testing.T) {
	cfg := plant()
	r0 := newRig(t, cfg) // a client first, to know its address
	addr := r0.cli.LocalEndpoint().String()
	r0.srv.Close()
	cfg.Notification.Recipients = []Recipient{{Address: &addr, ProcessID: 5, Confirmed: false, Transitions: []string{"offnormal", "fault", "normal"}, ValidDays: 127, From: "00:00:00", To: "23:59:59.99"}}
	r := newRig(t, cfg)
	r.cli, r.events = r0.cli, r0.events // the recipient
	r.target = client.Target{Endpoint: r.srv.Local()}
	r.srv.SetValues([]northbound.Value{{ID: "level", V: 95.0, Q: 192}})
	select {
	case d := <-r.events:
		n := d.Notification
		if n.EventObject != level || n.ToState != object.EventStateHighLimit || n.Priority != 10 || n.ProcessIdentifier != 5 {
			t.Fatalf("notification to %d prio %d pid %d obj %v", n.ToState, n.Priority, n.ProcessIdentifier, n.EventObject)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event notification")
	}
	waitFor(t, "an active event", func() bool { return r.srv.Status(context.Background()).ActiveEvents == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sum, err := r.cli.GetEventInformation(ctx, r.target, service.GetEventInformationRequest{})
	if err != nil || len(sum.Summaries) != 1 || sum.Summaries[0].Object != level {
		t.Fatalf("event information %v %+v", err, sum)
	}
	// A client enrolls itself: the recipient list goes to core.
	go keepRecipients(ctx, r.srv.core, r.srv)
	dev := oid(bacnet.ObjectTypeDevice, 99)
	d := object.Destination{ValidDays: 127, To: bacnet.Time{Hour: 23, Minute: 59, Second: 59, Hundredths: 99}, Device: &dev, ProcessID: 9, Confirmed: true, Transitions: 7}
	nc := oid(bacnet.ObjectTypeNotificationClass, 1)
	if err := r.cli.AddListElement(ctx, r.target, service.ListElementRequest{Object: nc, Property: prop(bacnet.PropertyRecipientList), Elements: d.Elements()}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the recipients at core", func() bool {
		r.core.mu.Lock()
		defer r.core.mu.Unlock()
		return len(r.core.recipients) == 1
	})
	got := r.core.recipients[0]
	list, _ := json.Marshal(got["recipients"])
	if !strings.Contains(string(list), `"device":99`) || !strings.Contains(string(list), `"address":"`+addr+`"`) || got["client"] != addr {
		t.Fatalf("recipients at core %+v", got)
	}
}

func TestServer_TrendLogAndViews(t *testing.T) {
	cfg := plant()
	cfg.StructuredViews = true
	r := newRig(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tl := oid(bacnet.ObjectTypeTrendLog, 1)
	if got := r.read(t, tl, bacnet.PropertyObjectName); got.Character.Value != "AHU 1/level (trend log)" {
		t.Fatalf("trend log name %+v", got)
	}
	waitFor(t, "a logged record", func() bool { return r.read(t, tl, bacnet.PropertyRecordCount).Unsigned >= 1 })
	ack, err := r.cli.ReadRange(ctx, r.target, service.ReadRangeRequest{Object: tl, Property: prop(bacnet.PropertyLogBuffer)})
	if err != nil || len(ack.LogRecords) == 0 {
		t.Fatalf("ReadRange %v %+v", err, ack)
	}
	// The root view: the folders AHU 1 and Site, and the object at the root.
	root := oid(bacnet.ObjectTypeStructuredView, 1)
	subs := r.read(t, root, bacnet.PropertySubordinateList)
	ann := r.read(t, root, bacnet.PropertySubordinateAnnotations)
	if len(ann.Elements) != 3 || ann.Elements[0].Value.Character.Value != "AHU 1" || ann.Elements[2].Value.Character.Value != "hours" || len(subs.Elements) == 0 {
		t.Fatalf("root view %+v / %+v", subs, ann)
	}
	if got := r.read(t, oid(bacnet.ObjectTypeStructuredView, 2), bacnet.PropertyObjectName); got.Character.Value != "AHU 1/" {
		t.Fatalf("folder view %+v", got)
	}
}

func TestServer_DeviceManagement(t *testing.T) {
	cfg := plant()
	cfg.Password = "letmein"
	r := newRig(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wrong := bacnet.CharacterString{Value: "guess"}
	right := bacnet.CharacterString{Value: "letmein"}
	if err := r.cli.ReinitializeDevice(ctx, r.target, service.ReinitializeDeviceRequest{State: service.ReinitializedWarmstart, Password: &wrong}); err == nil {
		t.Fatal("a wrong password reinitialized")
	}
	if err := r.cli.ReinitializeDevice(ctx, r.target, service.ReinitializeDeviceRequest{State: service.ReinitializedWarmstart, Password: &right}); err != nil {
		t.Fatal(err)
	}
	if !r.logs.has("ReinitializeDevice WARMSTART from 127.0.0.1:") {
		t.Fatalf("not logged: %v", r.logs.lines)
	}
	if err := r.cli.ReinitializeDevice(ctx, r.target, service.ReinitializeDeviceRequest{State: service.ReinitializedStartBackup, Password: &right}); err == nil {
		t.Fatal("a backup was acknowledged")
	}
	if err := r.cli.DeviceCommunicationControl(ctx, r.target, service.DeviceCommunicationControlRequest{EnableDisable: service.EnableDisableDisableInitiation, Password: &wrong}); err == nil {
		t.Fatal("DCC with a wrong password")
	}
	if err := r.cli.DeviceCommunicationControl(ctx, r.target, service.DeviceCommunicationControlRequest{EnableDisable: service.EnableDisableEnable, Password: &right}); err != nil {
		t.Fatal(err)
	}
	// A new password starts the device again with it.
	cfg.Password, cfg.Version = "other", 2
	if err := r.srv.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	r.target = client.Target{Endpoint: r.srv.Local()}
	if err := r.cli.ReinitializeDevice(ctx, r.target, service.ReinitializeDeviceRequest{State: service.ReinitializedColdstart, Password: &right}); err == nil {
		t.Fatal("the old password still works")
	}
}

func TestServer_BBMD(t *testing.T) {
	lo := loopbackInterface(t)
	cfg := plant()
	cfg.BBMD = BBMD{Enabled: true, Peers: []string{"127.0.0.2:47808"}, ForeignDevices: true}
	f := &fakeCore{cfg: cfg, values: plantValues(), refuse: map[string]map[string]any{}}
	hs := httptest.NewServer(f)
	defer hs.Close()
	s := New(&northbound.Core{URL: hs.URL, Token: "tok", Name: "bacnet-server", HTTP: hs.Client()}, 0, lo, "test", t.Logf)
	s.listen = loopback
	if err := s.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cli, err := client.New(client.WithLocalAddr("127.0.0.1:0"), client.WithForeignDevice(client.ForeignDeviceConfig{BBMD: s.Local(), TTL: 60 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cli.WaitForeignDeviceRegistered(ctx); err != nil {
		t.Fatal(err)
	}
	bdt, err := cli.ReadBroadcastDistributionTable(ctx, s.Local())
	if err != nil || len(bdt) != 2 || bdt[1].Endpoint.String() != "127.0.0.2:47808" {
		t.Fatalf("BDT %v %+v", err, bdt)
	}
	if st := s.Status(ctx); st.ForeignDevices != 1 {
		t.Fatalf("foreign devices %d", st.ForeignDevices)
	}
}

// loopbackInterface is the name of this host's loopback interface (the BBMD's address is its interface's).
func loopbackInterface(t *testing.T) string {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 {
			return i.Name
		}
	}
	t.Skip("no loopback interface")
	return ""
}

func TestRun_ReportsAndStops(t *testing.T) {
	cfg := plant()
	f := &fakeCore{cfg: cfg, values: plantValues(), refuse: map[string]map[string]any{}}
	hs := httptest.NewServer(f)
	defer hs.Close()
	u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := u.LocalAddr().(*net.UDPAddr).Port
	_ = u.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	logs := &logBook{}
	go func() {
		done <- Run(ctx, &northbound.Core{URL: hs.URL, Token: "tok", Name: "bacnet-server", HTTP: hs.Client()}, "test", port, "", logs.logf)
	}()
	waitFor(t, "a status", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.status != nil
	})
	// A new config version is taken from the values poll.
	f.mu.Lock()
	f.cfg.Version, f.cfg.Device.Location = 2, "Roof"
	f.mu.Unlock()
	waitFor(t, "config 2", func() bool { return logs.has("config 2 taken") })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestCheck(t *testing.T) {
	bad := func(edit func(*Config)) error {
		c := plant()
		edit(&c)
		return c.check()
	}
	if err := bad(func(*Config) {}); err != nil {
		t.Fatal(err)
	}
	for what, edit := range map[string]func(*Config){
		"type":      func(c *Config) { c.Points[0].ObjectType = "loop" },
		"data type": func(c *Config) { c.Points[0].DataType = "string" },
		"input":     func(c *Config) { c.Points[2].Writable = true },
		"json":      func(c *Config) { c.Points[7].Writable = true },
		"twice":     func(c *Config) { c.Points[1].Instance = 1 },
		"name":      func(c *Config) { c.Points[1].Path = "AHU 1/temp" },
		"states":    func(c *Config) { c.Points[4].StateText = []string{"a"} },
		"recipient": func(c *Config) {
			c.Notification.Recipients = []Recipient{{ValidDays: 127, From: "00:00:00", To: "23:59:59"}}
		},
		"device": func(c *Config) { c.Device.Instance = 4194303 },
	} {
		if bad(edit) == nil {
			t.Errorf("%s: taken", what)
		}
	}
}

func TestRecipientsRoundTrip(t *testing.T) {
	dev, ip, mac := uint32(12), "10.0.0.5:47808", "0x0c"
	for _, r := range []Recipient{
		{Device: &dev, ProcessID: 1, Confirmed: true, Transitions: []string{"offnormal"}, ValidDays: 31, From: "08:00:00", To: "17:30:00"},
		{Address: &ip, ProcessID: 2, Transitions: []string{"fault", "normal"}, ValidDays: 127, From: "00:00:00", To: "23:59:59.99"},
		{Address: &mac, Network: 5, ProcessID: 3, Transitions: []string{"offnormal", "fault", "normal"}, ValidDays: 96, From: "00:00:00", To: "23:59:59"},
	} {
		d, err := destinationOf(r)
		if err != nil {
			t.Fatal(err)
		}
		if got := signature(recipientOf(d)); got != signature(r) {
			t.Errorf("round trip %s, want %s", got, signature(r))
		}
	}
}

func TestInterfaceOf(t *testing.T) {
	lo := loopbackInterface(t)
	name, addr, err := interfaceOf(lo)
	if err != nil || name != lo || !addr.IsLoopback() {
		t.Fatalf("by name: %q %v %v", name, addr, err)
	}
	if n, a, err := interfaceOf(addr.String()); err != nil || n != lo || a != addr {
		t.Fatalf("by address: %q %v %v", n, a, err)
	}
	if n, a, err := interfaceOf(""); err != nil || n != "" || a.IsValid() {
		t.Fatalf("every interface: %q %v %v", n, a, err)
	}
	for _, bad := range []string{"no-such-nic", "192.0.2.77"} {
		if _, _, err := interfaceOf(bad); err == nil {
			t.Errorf("%s: taken", bad)
		}
	}
}

// Commanded is what clients command now: an object with a slot of its priority array set, not one relinquished, not a
// value written without a priority array.
func TestServer_Commanded(t *testing.T) {
	r := newRig(t, plant())
	if c := r.srv.Commanded(); len(c) != 0 {
		t.Fatalf("nothing commanded yet: %v", c)
	}
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.RealValue(22.5), 8); err != nil {
		t.Fatal(err)
	}
	if err := r.write(temp, bacnet.PropertyPresentValue, bacnet.RealValue(23.5), 0); err != nil {
		t.Fatal(err)
	}
	if c := r.srv.Commanded(); len(c) != 1 || c["setpoint"] != 22.5 {
		t.Fatalf("commanded %v", c)
	}
	if err := r.write(setpoint, bacnet.PropertyPresentValue, bacnet.NullValue(), 8); err != nil {
		t.Fatal(err)
	}
	if c := r.srv.Commanded(); len(c) != 0 {
		t.Fatalf("relinquished, still commanded: %v", c)
	}
}
