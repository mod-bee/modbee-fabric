// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/ocpptest"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "ocpp", func(a string) error {
		_, err := parse(a)
		return err
	})
}

func TestAddressesParse(t *testing.T) {
	for in, want := range map[string]string{
		"CP1/1/meter/Current.Import/L1":                "1/meter/Current.Import/L1",
		"CP1/1/meter/Temperature@Body":                 "1/meter/Temperature@Body",
		"CP1/1/meter/Voltage/L1-N@Outlet":              "1/meter/Voltage/L1-N",
		"CP1/2.1/status":                               "2.1/status",
		"CP1/heartbeat":                                "heartbeat",
		"CP1/boot/vendor":                              "boot/vendor",
		"CP1/config/HeartbeatInterval":                 "config/HeartbeatInterval",
		"CP1/variable/EVSE@1/Power:MaxSet":             "variable/EVSE@1/Power:MaxSet",
		"CP1/variable/OCPPCommCtrlr/HeartbeatInterval": "variable/OCPPCommCtrlr/HeartbeatInterval:Actual",
		"CP1/dataTransfer/com.vendor/ping":             "dataTransfer/com.vendor/ping",
		"CP1/1/limit/A":                                "1/limit/A",
		"CP1/call/GetLocalListVersion":                 "call/GetLocalListVersion",
	} {
		a, err := parse(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := cacheKey(a); got != want {
			t.Errorf("%s: key %q, want %q", in, got, want)
		}
	}
}

// Every answer the central system gives a station's CALL passes its version's schema, whatever the request holds.
func TestEveryAnswerValidates(t *testing.T) {
	cfg, _ := parseConfig(`{}`)
	st := newStation(&endpoint{cfg: cfg, reports: map[int]chan doc{}}, "CP1")
	for _, v := range Versions {
		n := 0
		for name, a := range actions[v] {
			if a.Send || a.From == ocpp.CSMS {
				continue
			}
			req := doc{}
			if name == "GetCertificateChainStatus" {
				req, _ = decode(json.RawMessage(`{"certificateStatusRequests":[{"source":"OCSP","urls":["http://ocsp.example"],"certificateHashData":{"hashAlgorithm":"SHA256","issuerNameHash":"aa","issuerKeyHash":"bb","serialNumber":"01"}}]}`))
			}
			raw, _ := json.Marshal(st.answer(v, name, req))
			if err := validateResponse(v, name, raw); err != nil {
				t.Errorf("OCPP %s %s: %s: %v", v, name, raw, err)
			}
			n++
		}
		if n < 13 {
			t.Fatalf("OCPP %s: only %d actions a station sends", v, n)
		}
	}
}

func TestScaledIsExact(t *testing.T) {
	for _, c := range []struct {
		v    float64
		unit string
		mult int
		want float64
	}{{7.4, "kW", 0, 7400}, {2.5, "kWh", 0, 2500}, {0.1, "Wh", 3, 100}, {1.2e2, "kvar", -1, 12000}, {16.1, "A", 0, 16.1}} {
		if got, _ := scaled(c.v, c.unit, c.mult); got != c.want {
			t.Errorf("%v %s ×10^%d = %v, want %v", c.v, c.unit, c.mult, got, c.want)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// harness is a central system on a free port and a station (go-ocpp's) connected to it.
type harness struct {
	t      *testing.T
	cn     *conn
	dialed chan struct{}
	derr   error
	client *client.Client
	rec    *ocpptest.Recorder
	ctx    context.Context
	items  int
	port   int
}

func start(t *testing.T, v ocpp.Version, cfg string, rec *ocpptest.Recorder, opts ...client.Option) *harness {
	t.Helper()
	port := freePort(t)
	if cfg == "" {
		cfg = "{}"
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(cfg), &m)
	m["port"], m["bindAddress"] = port, "127.0.0.1"
	raw, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	h := &harness{t: t, rec: rec, ctx: ctx, dialed: make(chan struct{}), port: port}
	go func() {
		defer close(h.dialed)
		c, err := New().Dial(ctx, string(raw))
		if err != nil {
			h.derr = err
			return
		}
		h.cn = c.(*conn)
		t.Cleanup(func() { _ = c.Close() })
	}()
	scheme := "ws"
	if strings.Contains(cfg, `"tls"`) || strings.Contains(cfg, `"mtls"`) {
		scheme = "wss"
	}
	url := fmt.Sprintf("%s://127.0.0.1:%d/ocpp/CP1", scheme, port)
	opts = append([]client.Option{client.WithHandler(v, rec)}, opts...)
	if scheme == "ws" {
		opts = append(opts, client.WithInsecureTransport())
	}
	cl, err := client.New(url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := cl.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	h.client = cl
	return h
}

// conn is the central system's connection, dialled once the station has said something.
func (h *harness) conn() *conn {
	h.t.Helper()
	<-h.dialed
	if h.derr != nil {
		h.t.Fatal(h.derr)
	}
	return h.cn
}

// send has the station send action, and returns the central system's answer.
func (h *harness) send(action, payload string) doc {
	h.t.Helper()
	var resp json.RawMessage
	if err := h.client.Call(h.ctx, action, json.RawMessage(payload), &resp); err != nil {
		h.t.Fatalf("%s: %v", action, err)
	}
	d, _ := decode(resp)
	return d
}

func (h *harness) item(address string, w pb.WireType) *pb.Item {
	h.items++
	return &pb.Item{ItemId: uint32(h.items), Address: address, WireType: w}
}

// read reads one point and returns its value, failing on a bad quality.
func (h *harness) read(address string, w pb.WireType) any {
	h.t.Helper()
	vs, err := h.conn().Read(h.ctx, []*pb.Item{h.item(address, w)})
	if err != nil {
		h.t.Fatal(err)
	}
	if vs[0].GetQuality() != drv.QualityGood {
		h.t.Fatalf("%s: quality %d", address, vs[0].GetQuality())
	}
	v, _ := drv.FromValue(vs[0])
	return v
}

func (h *harness) write(address string, w pb.WireType, v any) *pb.WriteStatus {
	h.t.Helper()
	it := h.item(address, w)
	ws, err := h.conn().Write(h.ctx, []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.ItemId, v, 0)}})
	if err != nil {
		h.t.Fatal(err)
	}
	return ws[0]
}

func TestCentralSystemOCPP16(t *testing.T) {
	rec := ocpptest.NewRecorder().
		Answer("RemoteStartTransaction", `{"status":"Accepted"}`).
		Answer("RemoteStopTransaction", `{"status":"Accepted"}`).
		Answer("SetChargingProfile", `{"status":"Accepted"}`).
		Answer("GetCompositeSchedule", `{"status":"Accepted","connectorId":2,"chargingSchedule":{"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":20}]}}`).
		Answer("ChangeConfiguration", `{"status":"Accepted"}`).
		Answer("GetConfiguration", `{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"120"}],"unknownKey":[]}`).
		Answer("UnlockConnector", `{"status":"Unlocked"}`).
		Answer("Reset", `{"status":"Rejected"}`).
		Answer("GetLocalListVersion", `{"listVersion":4}`).
		Answer("SendLocalList", `{"status":"Accepted"}`)
	h := start(t, ocpp.V16, `{"authorization":"list","idTags":"TAG1, TAG2","heartbeatS":60}`, rec)

	boot := h.send("BootNotification", `{"chargePointVendor":"Acme","chargePointModel":"Wallbox 22","chargePointSerialNumber":"S-1","firmwareVersion":"2.3"}`)
	if boot["status"] != "Accepted" || fmt.Sprint(boot["interval"]) != "60" {
		t.Fatalf("boot answer %v", boot)
	}
	h.send("StatusNotification", `{"connectorId":1,"errorCode":"NoError","status":"Preparing"}`)
	if a := h.send("Authorize", `{"idTag":"TAG9"}`); sub(a, "idTagInfo")["status"] != "Invalid" {
		t.Fatalf("an idTag off the list: %v", a)
	}
	tx := h.send("StartTransaction", `{"connectorId":1,"idTag":"TAG1","meterStart":1000,"timestamp":"2026-12-09T10:00:00Z"}`)
	if sub(tx, "idTagInfo")["status"] != "Accepted" {
		t.Fatalf("start answer %v", tx)
	}
	h.send("MeterValues", `{"connectorId":1,"meterValue":[{"timestamp":"2026-12-09T10:01:00Z","sampledValue":[
		{"value":"2.5","measurand":"Energy.Active.Import.Register","unit":"kWh"},
		{"value":"16.1","measurand":"Current.Import","phase":"L1","unit":"A"},
		{"value":"31","measurand":"Temperature","location":"Body","unit":"Celsius"}]}]}`)
	h.send("Heartbeat", `{}`)

	for addr, want := range map[string]any{
		"CP1/connected": true, "CP1/version": "1.6", "CP1/boot/vendor": "Acme", "CP1/boot/model": "Wallbox 22",
		"CP1/1/status": "Preparing", "CP1/1/errorCode": "NoError", "CP1/1/transaction/active": true, "CP1/1/transaction/idTag": "TAG1",
		"CP1/1/meter/Energy.Active.Import.Register": 2500.0, "CP1/1/meter/Current.Import/L1": 16.1, "CP1/1/meter/Temperature@Body": 31.0,
		"CP1/1/transaction/meterStart": 1000.0,
	} {
		w := pb.WireType_STRING
		switch want.(type) {
		case bool:
			w = pb.WireType_BOOL
		case float64:
			w = pb.WireType_FLOAT64
		}
		if got := h.read(addr, w); got != want {
			t.Errorf("%s = %v, want %v", addr, got, want)
		}
	}
	if _, ok := h.read("CP1/heartbeat", pb.WireType_DATETIME).(int64); !ok {
		t.Error("heartbeat is not a time")
	}

	// Commands.
	if ws := h.write("CP1/1/start", pb.WireType_STRING, "TAG2"); !ws.Ok || fmt.Sprint(mustValue(ws.ReadBack)) != "Accepted" {
		t.Fatalf("start: %+v", ws)
	}
	if got := rec.Wait(t, "RemoteStartTransaction"); !strings.Contains(string(got), `"idTag":"TAG2"`) || !strings.Contains(string(got), `"connectorId":1`) {
		t.Fatalf("RemoteStartTransaction %s", got)
	}
	if ws := h.write("CP1/1/stop", pb.WireType_BOOL, true); !ws.Ok {
		t.Fatalf("stop: %+v", ws)
	}
	if got := rec.Wait(t, "RemoteStopTransaction"); !strings.Contains(string(got), `"transactionId":`+fmt.Sprint(tx["transactionId"])) {
		t.Fatalf("RemoteStopTransaction %s", got)
	}
	// A limit nobody wrote yet reads the station's own: its composite schedule's limit now.
	if got := h.read("CP1/2/limit/A", pb.WireType_FLOAT64); got != 20.0 {
		t.Fatalf("limit before any write: %v", got)
	}
	if got := rec.Wait(t, "GetCompositeSchedule"); !strings.Contains(string(got), `"connectorId":2`) || !strings.Contains(string(got), `"chargingRateUnit":"A"`) {
		t.Fatalf("GetCompositeSchedule %s", got)
	}
	if ws := h.write("CP1/1/limit/A", pb.WireType_FLOAT64, 16.0); !ws.Ok || mustValue(ws.ReadBack) != 16.0 {
		t.Fatalf("limit: %+v", ws)
	}
	if got := rec.Wait(t, "SetChargingProfile"); !strings.Contains(string(got), `"TxDefaultProfile"`) || !strings.Contains(string(got), `"limit":16`) {
		t.Fatalf("SetChargingProfile %s", got)
	}
	if ws := h.write("CP1/config/HeartbeatInterval", pb.WireType_STRING, "120"); !ws.Ok || mustValue(ws.ReadBack) != "120" {
		t.Fatalf("config: %+v", ws)
	}
	if ws := h.write("CP1/1/unlock", pb.WireType_BOOL, true); !ws.Ok || mustValue(ws.ReadBack) != true {
		t.Fatalf("unlock: %+v", ws)
	}
	if ws := h.write("CP1/reset", pb.WireType_STRING, "Hard"); ws.Ok || !strings.Contains(ws.Error, "Rejected") {
		t.Fatalf("a refused reset: %+v", ws)
	}
	if ws := h.write("CP1/localList", pb.WireType_STRING, "TAG1, TAG2"); !ws.Ok {
		t.Fatalf("localList: %+v", ws)
	}
	if got := rec.Wait(t, "SendLocalList"); !strings.Contains(string(got), `"listVersion":5`) || !strings.Contains(string(got), `"idTag":"TAG2"`) {
		t.Fatalf("SendLocalList %s", got)
	}
	if ws := h.write("CP1/call/GetLocalListVersion", pb.WireType_JSON, map[string]any{}); !ws.Ok || !strings.Contains(fmt.Sprint(mustValue(ws.ReadBack)), "listVersion:4") {
		t.Fatalf("call: %+v", ws)
	}
	if ws := h.write("CP1/call/GetLocalListVersion", pb.WireType_JSON, map[string]any{"bogus": 1}); ws.Ok {
		t.Fatal("a request its schema refuses was sent")
	}
	if ws := h.write("CP1/heartbeat", pb.WireType_STRING, "x"); ws.Ok {
		t.Fatal("a reported point was written")
	}

	// Browse.
	var nodes []*pb.BrowseNode
	_ = h.conn().Browse(h.ctx, &pb.BrowseRequest{From: ""}, func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil })
	if len(nodes) != 1 || nodes[0].Address != "CP1" || !strings.Contains(nodes[0].Description, "Acme") {
		t.Fatalf("browse root %v", nodes)
	}
	nodes = nil
	_ = h.conn().Browse(h.ctx, &pb.BrowseRequest{From: "CP1/config"}, func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil })
	if len(nodes) != 1 || nodes[0].Address != "CP1/config/HeartbeatInterval" || !nodes[0].Writable {
		t.Fatalf("browse config %v", nodes)
	}
	nodes = nil
	_ = h.conn().Browse(h.ctx, &pb.BrowseRequest{From: "CP1/1/meter"}, func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil })
	if len(nodes) != 3 {
		t.Fatalf("browse meter %v", nodes)
	}
	for _, n := range nodes {
		if _, err := New().Validate(&pb.Item{Address: n.Address, WireType: n.WireType}); err != nil {
			t.Errorf("browsed %s: %v", n.Address, err)
		}
	}

	// A station that leaves: its points read not connected, connected reads false, and the link fails.
	_ = h.client.Close()
	select {
	case err := <-h.conn().Failed():
		if !strings.Contains(err.Error(), "CP1 left") {
			t.Fatalf("failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the link did not fail when the last station left")
	}
	vs, _ := h.conn().Read(h.ctx, []*pb.Item{h.item("CP1/1/status", pb.WireType_STRING), h.item("CP1/connected", pb.WireType_BOOL)})
	if vs[0].GetQuality() != drv.QualityNotConnected {
		t.Fatalf("a gone station's point: quality %d", vs[0].GetQuality())
	}
	if v, _ := drv.FromValue(vs[1]); v != false {
		t.Fatalf("connected = %v", v)
	}
}

func mustValue(v *pb.Value) any {
	x, _ := drv.FromValue(v)
	return x
}

func TestCentralSystemOCPP201(t *testing.T) {
	rec := ocpptest.NewRecorder().
		Answer("RequestStartTransaction", `{"status":"Accepted"}`).
		Answer("RequestStopTransaction", `{"status":"Accepted"}`).
		Answer("SetChargingProfile", `{"status":"Accepted"}`).
		Answer("SetVariables", `{"setVariableResult":[{"attributeStatus":"Accepted","component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`).
		Answer("GetVariables", `{"getVariableResult":[{"attributeStatus":"Accepted","attributeValue":"90","component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`).
		Answer("GetBaseReport", `{"status":"Accepted"}`).
		Answer("ChangeAvailability", `{"status":"Scheduled"}`).
		Answer("ClearChargingProfile", `{"status":"Accepted"}`)
	h := start(t, ocpp.V201, `{"security":"basic","password":"s3cret-s3cret"}`, rec, client.WithBasicAuth("CP1", "s3cret-s3cret"))

	h.send("BootNotification", `{"reason":"PowerUp","chargingStation":{"vendorName":"Acme","model":"DC 50","modem":{"iccid":"8931"}}}`)
	h.send("StatusNotification", `{"timestamp":"2026-12-09T10:00:00Z","connectorStatus":"Occupied","evseId":1,"connectorId":2}`)
	h.send("TransactionEvent", `{"eventType":"Started","timestamp":"2026-12-09T10:00:05Z","triggerReason":"Authorized","seqNo":0,
		"transactionInfo":{"transactionId":"T-77","chargingState":"Charging"},"evse":{"id":1,"connectorId":2},"idToken":{"idToken":"TAG1","type":"ISO14443"},
		"meterValue":[{"timestamp":"2026-12-09T10:00:05Z","sampledValue":[{"value":12.5,"context":"Transaction.Begin","unitOfMeasure":{"unit":"kWh"}}]}]}`)
	h.send("MeterValues", `{"evseId":1,"meterValue":[{"timestamp":"2026-12-09T10:01:00Z","sampledValue":[{"value":7.2,"measurand":"Power.Active.Import","unitOfMeasure":{"unit":"kW"}},{"value":230,"measurand":"Voltage","phase":"L1-N","unitOfMeasure":{"unit":"V","multiplier":0}}]}]}`)
	h.send("NotifyEvent", `{"generatedAt":"2026-12-09T10:02:00Z","seqNo":0,"eventData":[{"eventId":1,"timestamp":"2026-12-09T10:02:00Z","trigger":"Delta","actualValue":"true","eventNotificationType":"HardWiredNotification","component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Problem"}}]}`)

	for addr, want := range map[string]any{
		"CP1/version": "2.0.1", "CP1/boot/model": "DC 50", "CP1/boot/iccid": "8931", "CP1/boot/reason": "PowerUp",
		"CP1/1/status": "Occupied", "CP1/1.2/status": "Occupied", "CP1/1/transaction/id": "T-77", "CP1/1/transaction/state": "Charging",
		"CP1/1/transaction/meterStart": 12500.0, "CP1/1/meter/Power.Active.Import": 7200.0, "CP1/1/meter/Voltage/L1-N": 230.0,
	} {
		w := pb.WireType_STRING
		if _, ok := want.(float64); ok {
			w = pb.WireType_FLOAT64
		}
		if got := h.read(addr, w); got != want {
			t.Errorf("%s = %v, want %v", addr, got, want)
		}
	}
	if v, ok := h.conn().ep.known("CP1").get("variable/EVSE@1/Problem:Actual"); !ok || v.v != "true" {
		t.Errorf("NotifyEvent's actual value: %v", v.v)
	}
	if ws := h.write("CP1/1/start", pb.WireType_STRING, "TAG5"); !ws.Ok {
		t.Fatalf("start: %+v", ws)
	}
	if got := rec.Wait(t, "RequestStartTransaction"); !strings.Contains(string(got), `"evseId":1`) || !strings.Contains(string(got), `"TAG5"`) {
		t.Fatalf("RequestStartTransaction %s", got)
	}
	if ws := h.write("CP1/1/stop", pb.WireType_BOOL, true); !ws.Ok {
		t.Fatalf("stop: %+v", ws)
	}
	if got := rec.Wait(t, "RequestStopTransaction"); !strings.Contains(string(got), `"T-77"`) {
		t.Fatalf("RequestStopTransaction %s", got)
	}
	if ws := h.write("CP1/0/limit/W", pb.WireType_FLOAT64, 11000.0); !ws.Ok {
		t.Fatalf("limit: %+v", ws)
	}
	if got := rec.Wait(t, "SetChargingProfile"); !strings.Contains(string(got), `"ChargingStationMaxProfile"`) || !strings.Contains(string(got), `"chargingRateUnit":"W"`) {
		t.Fatalf("SetChargingProfile %s", got)
	}
	if ws := h.write("CP1/0/clearLimit", pb.WireType_STRING, "clear"); !ws.Ok {
		t.Fatalf("clearLimit: %+v", ws)
	}
	if got := rec.Wait(t, "ClearChargingProfile"); !strings.Contains(string(got), `"chargingProfileId":1000`) {
		t.Fatalf("ClearChargingProfile %s", got)
	}
	if ws := h.write("CP1/variable/OCPPCommCtrlr/HeartbeatInterval", pb.WireType_STRING, "90"); !ws.Ok || mustValue(ws.ReadBack) != "90" {
		t.Fatalf("variable: %+v", ws)
	}
	if ws := h.write("CP1/1/availability", pb.WireType_BOOL, false); !ws.Ok || mustValue(ws.ReadBack) != true {
		t.Fatalf("availability: %+v", ws)
	}
	if got := rec.Wait(t, "ChangeAvailability"); !strings.Contains(string(got), `"Inoperative"`) {
		t.Fatalf("ChangeAvailability %s", got)
	}
	if ws := h.write("CP1/config/X", pb.WireType_STRING, "1"); ws.Ok {
		t.Fatal("a 1.6 configuration key written on 2.0.1")
	}

	// Browse of the device model: GetBaseReport, then the station's NotifyReport parts.
	go func() {
		raw := rec.Wait(t, "GetBaseReport")
		var req struct {
			RequestID int `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		for i, part := range []string{
			`{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"variableAttribute":[{"type":"Actual","value":"90","mutability":"ReadWrite"}],"variableCharacteristics":{"dataType":"integer","unit":"s","supportsMonitoring":false}}`,
			`{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"},"variableAttribute":[{"type":"Actual","value":"7200","mutability":"ReadOnly"},{"type":"MaxSet","value":"22000"}],"variableCharacteristics":{"dataType":"decimal","supportsMonitoring":false}}`,
		} {
			var resp json.RawMessage
			_ = h.client.Call(h.ctx, "NotifyReport", json.RawMessage(fmt.Sprintf(`{"requestId":%d,"generatedAt":"2026-12-09T10:03:00Z","seqNo":%d,"tbc":%v,"reportData":[%s]}`, req.RequestID, i, i == 0, part)), &resp)
		}
	}()
	var nodes []*pb.BrowseNode
	if err := h.conn().Browse(h.ctx, &pb.BrowseRequest{From: "CP1/variable"}, func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil }); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range nodes {
		got = append(got, fmt.Sprintf("%s:%v", n.Address, n.Writable))
		if _, err := New().Validate(&pb.Item{Address: n.Address, WireType: n.WireType}); err != nil {
			t.Errorf("browsed %s: %v", n.Address, err)
		}
	}
	if want := "CP1/variable/EVSE@1/Power:false CP1/variable/EVSE@1/Power:MaxSet:true CP1/variable/OCPPCommCtrlr/HeartbeatInterval:true"; strings.Join(got, " ") != want {
		t.Fatalf("browse variables: %s", strings.Join(got, " "))
	}
	if v, _ := h.conn().ep.known("CP1").get("variable/EVSE@1/Power:MaxSet"); v.v != "22000" {
		t.Fatalf("a reported variable: %v", v.v)
	}
}

func TestCentralSystemOCPP21(t *testing.T) {
	rec := ocpptest.NewRecorder().Answer("Reset", `{"status":"Accepted"}`)
	h := start(t, ocpp.V21, "", rec)
	h.send("BootNotification", `{"reason":"PowerUp","chargingStation":{"vendorName":"Acme","model":"V2X"}}`)
	if err := h.client.Send(h.ctx, "NotifyPeriodicEventStream", json.RawMessage(`{"id":3,"pending":0,"basetime":"2026-12-09T10:00:00Z","data":[{"t":1.5,"v":"230.1"}]}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if v := h.read("CP1/last/NotifyPeriodicEventStream", pb.WireType_JSON); !strings.Contains(fmt.Sprint(v), "230.1") {
		t.Fatalf("the SEND: %v", v)
	}
	if v := h.read("CP1/version", pb.WireType_STRING); v != "2.1" {
		t.Fatalf("version %v", v)
	}
	if ws := h.write("CP1/reset", pb.WireType_BOOL, true); !ws.Ok || mustValue(ws.ReadBack) != true {
		t.Fatalf("reset: %+v", ws)
	}
	if got := rec.Wait(t, "Reset"); !strings.Contains(string(got), `"OnIdle"`) {
		t.Fatalf("Reset %s", got)
	}
}

// A station signing in with the wrong password, or one not on the list, is refused.
func TestStationsRefused(t *testing.T) {
	port := freePort(t)
	cfg := fmt.Sprintf(`{"port":%d,"bindAddress":"127.0.0.1","security":"basic","password":"right-password","stations":"CP1, CP2"}`, port)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		if c, err := New().Dial(ctx, cfg); err == nil {
			_ = c.Close()
		}
	}()
	time.Sleep(200 * time.Millisecond)
	for id, pw := range map[string]string{"CP1": "wrong-password", "CP3": "right-password"} {
		cl, err := client.New(fmt.Sprintf("ws://127.0.0.1:%d/ocpp/%s", port, id), client.WithHandler(ocpp.V16, ocpptest.NewRecorder()), client.WithInsecureTransport(), client.WithBasicAuth(id, pw))
		if err != nil {
			t.Fatal(err)
		}
		if err := cl.Connect(ctx); err == nil {
			t.Errorf("%s with %s was let in", id, pw)
		}
		_ = cl.Close()
	}
}

// A listen address that is not this machine's: the central system says it cannot listen.
func TestCannotListen(t *testing.T) {
	_, err := New().Dial(context.Background(), `{"port":9000,"bindAddress":"192.0.2.1"}`)
	if err == nil || !strings.Contains(err.Error(), "cannot listen") {
		t.Fatalf("got %v", err)
	}
}

func TestConfigRefusals(t *testing.T) {
	for cfg, want := range map[string]string{
		`{"port":80}`:                       "1024 to 65535",
		`{"security":"basic"}`:              "password",
		`{"security":"tls","password":"x"}`: "certificate and key",
		`{"authorization":"maybe"}`:         "accept or list",
	} {
		if _, err := parseConfig(cfg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", cfg, err)
		}
	}
}

// A station that connects and talks without booting (the gateway restarted under it) is asked for its BootNotification.
func TestAStationThatDoesNotBootIsAskedTo(t *testing.T) {
	rec := ocpptest.NewRecorder().Answer("TriggerMessage", `{"status":"Accepted"}`)
	h := start(t, ocpp.V16, "", rec)
	h.send("StatusNotification", `{"connectorId":1,"errorCode":"NoError","status":"Available"}`)
	if got := rec.Wait(t, "TriggerMessage"); !strings.Contains(string(got), `"BootNotification"`) {
		t.Fatalf("TriggerMessage %s", got)
	}
	if v := h.read("CP1/1/status", pb.WireType_STRING); v != "Available" {
		t.Fatalf("status %v", v)
	}
}
