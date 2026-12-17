// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/auth"
	"github.com/otfabric/go-openadr/client"
	"github.com/otfabric/go-openadr/server"
	"github.com/otfabric/go-openadr/server/storage"
)

func item(id uint32, addr string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
}

func TestAddresses(t *testing.T) {
	for _, a := range []string{"event/tariff/PRICE", "event/tariff/PRICE/next", "program/site~1flex/active", "program/a~0b/event",
		"program/tariff/schedule", "report/tariff/USAGE", "report/tariff/USAGE/meter 1"} {
		p, err := parse(a)
		if err != nil || p.address() != a {
			t.Fatalf("%s: %+v %v", a, p, err)
		}
	}
	if p, _ := parse("program/site~1flex/active"); p.program != "site/flex" {
		t.Fatalf("program %q", p.program)
	}
	for _, a := range []string{"", "event/tariff", "event/tariff/PRICE/later", "program/tariff/price", "report/tariff", "price/x/y",
		"event//PRICE", "event/a~2/PRICE", "report/a/b/c/d", "event/" + strings.Repeat("x", 129) + "/PRICE"} {
		if _, err := parse(a); err == nil {
			t.Fatalf("%q accepted", a)
		}
	}
	for _, c := range []struct {
		addr string
		w    pb.WireType
		ok   bool
	}{
		{"program/t/active", pb.WireType_BOOL, true}, {"program/t/active", pb.WireType_FLOAT64, false},
		{"program/t/event", pb.WireType_STRING, true}, {"program/t/schedule", pb.WireType_JSON, true},
		{"program/t/schedule", pb.WireType_STRING, false}, {"event/t/PRICE", pb.WireType_FLOAT64, true},
		{"event/t/PRICE", pb.WireType_UINT16, false}, {"report/t/USAGE", pb.WireType_JSON, false}, {"report/t/USAGE", pb.WireType_INT32, true},
	} {
		if _, err := New().Validate(item(1, c.addr, c.w)); (err == nil) != c.ok {
			t.Fatalf("%s as %s: %v", c.addr, c.w, err)
		}
	}
}

func TestConfig(t *testing.T) {
	for _, c := range []struct{ json, problem string }{
		{`{"url":"ftp://x","venName":"v"}`, "not an http"},
		{`{"url":"https://vtn","venName":""}`, "VEN name"},
		{`{"url":"https://vtn","venName":"v","version":"2.0b"}`, "3.1.0 and 3.0.1"},
		{`{"url":"https://vtn","venName":"v","version":"3.0.1","clientId":"a"}`, "token URL"},
		{`{"url":"https://vtn","venName":"v","version":"3.0.1","targets":"g"}`, "target type"},
		{`{"url":"https://vtn","venName":"v","version":"3.0.1","notifications":"mqtt"}`, "no mqtt"},
		{`{"url":"https://vtn","venName":"v","notifications":"webhook"}`, "port"},
		{`{"url":"https://vtn","venName":"v","notifications":"webhook","webhookPort":9000}`, "URL the VTN calls"},
		{`{"url":"https://vtn","venName":"v","certPem":"x"}`, "go together"},
	} {
		if _, err := parseConfig(c.json); err == nil || !strings.Contains(err.Error(), c.problem) {
			t.Fatalf("%s: %v", c.json, err)
		}
	}
	c, err := parseConfig(`{"url":"https://vtn/","venName":"v","targets":" a, b ,"}`)
	if err != nil || c.URL != "https://vtn" || c.RefreshSeconds != 30 || c.Notifications != "poll" || fmt.Sprint(c.targets()) != "[a b]" {
		t.Fatalf("%+v %v", c, err)
	}
}

func at(s string) *time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return &t
}

func dur(s string) *oadr.Duration {
	d, _ := oadr.ParseDuration(s)
	return &d
}

// The payload in force is the more important event's, the next one the first to start, and nothing reads Bad.
func TestModel(t *testing.T) {
	one, two := 1, 2
	m := model{programs: []oadr.Program{{Metadata: oadr.Metadata{ID: "p"}, Name: "tariff"}}, events: []oadr.Event{
		{Metadata: oadr.Metadata{ID: "low"}, ProgramID: "p", Name: "base", Priority: &two, IntervalPeriod: &oadr.IntervalPeriod{Start: at("2026-01-01T00:00:00Z"), Duration: dur("PT1H")},
			Intervals: []oadr.Interval{{ID: 0, Payloads: []oadr.ValuesMap{{Type: "PRICE", Values: []oadr.Value{oadr.Number(0.2)}}}},
				{ID: 1, Payloads: []oadr.ValuesMap{{Type: "PRICE", Values: []oadr.Value{oadr.Number(0.3)}}}}}},
		{Metadata: oadr.Metadata{ID: "high"}, ProgramID: "p", Name: "peak", Priority: &one, IntervalPeriod: &oadr.IntervalPeriod{Start: at("2026-01-01T00:30:00Z"), Duration: dur("PT15M")},
			Intervals: []oadr.Interval{{ID: 0, Payloads: []oadr.ValuesMap{{Type: "PRICE", Values: []oadr.Value{oadr.Number(0.9)}}, {Type: "SIMPLE", Values: []oadr.Value{oadr.Number(3)}}}}}},
	}}
	now := *at("2026-01-01T00:10:00Z")
	m.lay(now, func(oadr.Event) time.Time { return now })
	read := func(addr string, w pb.WireType, t time.Time) *pb.Value {
		p, err := parse(addr)
		if err != nil {
			t0 := pb.Value{}
			return &t0
		}
		return m.value(item(1, addr, w), p, t)
	}
	val := func(v *pb.Value) any {
		if v.GetQuality() != drv.QualityGood {
			return "bad"
		}
		x, _ := drv.FromValue(v)
		return x
	}
	cases := []struct {
		addr string
		w    pb.WireType
		at   string
		want any
	}{
		{"event/tariff/PRICE", pb.WireType_FLOAT64, "2026-01-01T00:10:00Z", 0.2},
		{"event/tariff/PRICE", pb.WireType_FLOAT64, "2026-01-01T00:35:00Z", 0.9},
		{"event/tariff/PRICE", pb.WireType_FLOAT64, "2026-01-01T00:50:00Z", 0.2},
		{"event/tariff/PRICE", pb.WireType_FLOAT64, "2026-01-01T01:10:00Z", 0.3},
		{"event/tariff/PRICE", pb.WireType_FLOAT64, "2026-01-01T03:00:00Z", "bad"},
		{"event/tariff/PRICE/next", pb.WireType_FLOAT64, "2026-01-01T00:10:00Z", 0.9},
		{"event/tariff/SIMPLE", pb.WireType_INT32, "2026-01-01T00:40:00Z", int64(3)},
		{"event/tariff/SIMPLE", pb.WireType_INT32, "2026-01-01T00:10:00Z", "bad"},
		{"program/tariff/active", pb.WireType_BOOL, "2026-01-01T00:40:00Z", true},
		{"program/tariff/active", pb.WireType_BOOL, "2026-01-01T05:00:00Z", false},
		{"program/tariff/event", pb.WireType_STRING, "2026-01-01T00:40:00Z", "peak"},
		{"program/tariff/event", pb.WireType_STRING, "2026-01-01T05:00:00Z", ""},
		{"event/other/PRICE", pb.WireType_FLOAT64, "2026-01-01T00:10:00Z", "bad"},
		{"event/tariff/PRICE", pb.WireType_STRING, "2026-01-01T00:10:00Z", "0.2"},
	}
	for _, c := range cases {
		if got := val(read(c.addr, c.w, *at(c.at))); got != c.want {
			t.Fatalf("%s at %s read %v, not %v", c.addr, c.at, got, c.want)
		}
	}
	sched := read("program/tariff/schedule", pb.WireType_JSON, now)
	if !strings.Contains(sched.GetJson(), `"event":"peak"`) || strings.Count(sched.GetJson(), `"type"`) != 4 {
		t.Fatalf("schedule %s", sched.GetJson())
	}
}

// A report keeps one payload per type per interval, and one resource per name.
func TestPut(t *testing.T) {
	var r oadr.Report
	now := time.Now()
	put(&r, point{kind: kindReport, payload: "USAGE"}, 0, now, oadr.Number(1))
	put(&r, point{kind: kindReport, payload: "USAGE"}, 0, now, oadr.Number(2))
	put(&r, point{kind: kindReport, payload: "DEMAND"}, 0, now, oadr.Number(3))
	put(&r, point{kind: kindReport, payload: "USAGE", resource: "meter"}, 1, now, oadr.Number(4))
	if len(r.Resources) != 2 || len(r.PayloadDescriptors) != 2 || len(r.Resources[0].Intervals[0].Payloads) != 2 ||
		r.Resources[0].ResourceName != oadr.AggregatedReport || r.Resources[1].Intervals[0].ID != 1 {
		t.Fatalf("%+v", r)
	}
	if n, _ := r.Resources[0].Intervals[0].Payloads[0].Values[0].Number(); n != 2 {
		t.Fatalf("USAGE %v", n)
	}
}

// vtn is go-openadr's own VTN in the test, with a Business Logic client, a VEN client and WebSockets.
func vtn(t *testing.T) (*httptest.Server, *client.BL) {
	t.Helper()
	issuer, err := auth.NewIssuer(auth.IssuerConfig{Clients: []auth.Client{
		{ID: "bl", Secret: "bl-secret", Scopes: auth.BusinessLogicScopes()},
		{ID: "ven", Secret: "ven-secret", Scopes: auth.VENScopes()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	h, err := server.New(server.Config{Store: storage.NewMemory(), Validator: issuer, TokenHandler: issuer,
		TokenURL: "http://" + srv.Listener.Addr().String() + "/auth/token", WebSocket: &server.WebSocketConfig{}})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = h
	srv.Start()
	t.Cleanup(srv.Close)
	bl, err := client.NewBL(client.Config{BaseURL: srv.URL, Credentials: &client.Credentials{ClientID: "bl", ClientSecret: "bl-secret", TokenURL: srv.URL + "/auth/token"}})
	if err != nil {
		t.Fatal(err)
	}
	return srv, bl
}

func TestAgainstAVTN(t *testing.T) {
	srv, bl := vtn(t)
	url := srv.URL
	ctx := context.Background()
	prog, err := bl.CreateProgram(ctx, oadr.Program{Name: "tariff"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	price := func(v float64) oadr.Event {
		return oadr.Event{ProgramID: prog.ID, Name: "prices", IntervalPeriod: &oadr.IntervalPeriod{Start: &start, Duration: dur("PT1H")},
			ReportDescriptors: []oadr.ReportDescriptor{oadr.NewReportDescriptor("USAGE")},
			Intervals:         []oadr.Interval{{ID: 0, Payloads: []oadr.ValuesMap{{Type: "PRICE", Values: []oadr.Value{oadr.Number(v)}}}}}}
	}
	ev, err := bl.CreateEvent(ctx, price(0.4))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig(fmt.Sprintf(`{"url":%q,"clientId":"ven","clientSecret":"ven-secret","tokenUrl":%q,"venName":"gw","refreshSeconds":3600,"notifications":"websocket"}`, url, url+"/auth/token"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := dial(ctx, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	priceNow := item(1, "event/tariff/PRICE", pb.WireType_FLOAT64)
	readOne := func(it *pb.Item) any {
		v, err := c.Read(ctx, []*pb.Item{it})
		if err != nil || v[0].GetQuality() != drv.QualityGood {
			return nil
		}
		x, _ := drv.FromValue(v[0])
		return x
	}
	if got := readOne(priceNow); got != 0.4 {
		t.Fatalf("price %v", got)
	}
	// The VEN registered itself.
	if vens, err := bl.VENs(ctx, client.VENQuery{Name: "gw"}); err != nil || len(vens) != 1 {
		t.Fatalf("vens %v %v", vens, err)
	}
	// A change reaches it over the WebSocket, long before a refresh.
	e2 := price(0.7)
	e2.ID = ev.ID
	if _, err := bl.UpdateEvent(ctx, e2); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for readOne(priceNow) != 0.7 {
		if time.Now().After(deadline) {
			t.Fatalf("price still %v", readOne(priceNow))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A written report point is this VEN's report on the event, read back from what the VTN answered.
	usage := item(2, "report/tariff/USAGE", pb.WireType_FLOAT64)
	res, err := c.Write(ctx, []*pb.WriteItem{{Item: usage, Value: &pb.Value{V: &pb.Value_D{D: 12.5}}}})
	if err != nil || !res[0].GetOk() {
		t.Fatalf("write %v %v", res, err)
	}
	if got := readOne(usage); got != 12.5 {
		t.Fatalf("report read %v", got)
	}
	reps, err := bl.Reports(ctx, client.ReportQuery{EventID: ev.ID})
	if err != nil || len(reps) != 1 || reps[0].ClientName != "gw" {
		t.Fatalf("reports %+v %v", reps, err)
	}
	// What is published is not written.
	if res, _ := c.Write(ctx, []*pb.WriteItem{{Item: priceNow, Value: &pb.Value{V: &pb.Value_D{D: 1}}}}); res[0].GetOk() {
		t.Fatal("an event point was written")
	}
	// Browse: the program, then its points.
	var nodes []string
	_ = c.Browse(ctx, &pb.BrowseRequest{}, func(n *pb.BrowseNode) error { nodes = append(nodes, n.Address); return nil })
	_ = c.Browse(ctx, &pb.BrowseRequest{From: "program/tariff"}, func(n *pb.BrowseNode) error { nodes = append(nodes, n.Address); return nil })
	want := "program/tariff program/tariff/active program/tariff/event program/tariff/schedule event/tariff/PRICE event/tariff/PRICE/next report/tariff/USAGE"
	if strings.Join(nodes, " ") != want {
		t.Fatalf("browse %v", nodes)
	}
	// The VTN gone: the next refresh fails the connection, and reads fail until it is dialled again.
	srv.Close()
	c.notified()
	select {
	case err := <-c.Failed():
		if err == nil {
			t.Fatal("failed without a reason")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the connection did not fail")
	}
	if _, err := c.Read(ctx, []*pb.Item{priceNow}); err == nil {
		t.Fatal("a read of a failed connection succeeded")
	}
}

// A VTN that is not there: Dial says so.
func TestUnreachable(t *testing.T) {
	_, err := New().Dial(context.Background(), `{"url":"http://127.0.0.1:1","venName":"v","timeoutMs":500}`)
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("%v", err)
	}
}
