// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocppstation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/ocpptest"
	"github.com/otfabric/go-ocpp/server"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is gateway-core's side of the station: its internal API and /api/v1/live.
type fakeCore struct {
	mu     sync.Mutex
	cfg    Config
	writes []map[string]any
	status Status
	refuse map[string]bool // tag ids whose writes core refuses
	live   chan []northbound.Value
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(northbound.Header) != "secret" {
		http.Error(w, `{"message":"no"}`, http.StatusUnauthorized)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/api/v1/live":
		f.serveLive(w, r)
	case "/api/v1/ocpp-station/internal/config":
		f.mu.Lock()
		defer f.mu.Unlock()
		reply(f.cfg)
	case "/api/v1/ocpp-station/internal/status":
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewDecoder(r.Body).Decode(&f.status)
	case "/api/v1/ocpp-station/internal/write":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.writes = append(f.writes, in)
		if f.refuse[in["tagId"].(string)] {
			reply(map[string]any{"ok": false, "error": "the device refused it"})
			return
		}
		reply(map[string]any{"ok": true, "value": in["value"], "quality": 192})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCore) serveLive(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx := r.Context()
	if _, _, err := ws.Read(ctx); err != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case vals := <-f.live:
			b, _ := json.Marshal(map[string]any{"type": "values", "values": vals})
			if ws.Write(ctx, websocket.MessageText, b) != nil {
				return
			}
		}
	}
}

// written is the value core was asked to write to a tag, waiting for it.
func (f *fakeCore) written(t *testing.T, tagID string) any {
	t.Helper()
	for i := 0; i < 100; i++ {
		f.mu.Lock()
		for _, w := range f.writes {
			if w["tagId"] == tagID {
				f.mu.Unlock()
				return w["value"]
			}
		}
		f.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("nothing written to %s", tagID)
	return nil
}

type harness struct {
	core *fakeCore
	csms *ocpptest.Recorder
	srv  *server.Server
	ctx  context.Context
	t    *testing.T
}

func points() []Point {
	return []Point{
		{TagID: "status1", Path: "EV/1/status", DataType: "string", Connector: 1, Role: "status"},
		{TagID: "energy1", Path: "EV/1/energy", DataType: "float", Connector: 1, Role: "meter", Measurand: "Energy.Active.Import.Register", Unit: "kWh"},
		{TagID: "amps1", Path: "EV/1/amps", DataType: "float", Connector: 1, Role: "meter", Measurand: "Current.Import", Phase: "L1", Unit: "A"},
		{TagID: "tx1", Path: "EV/1/charging", DataType: "bool", Connector: 1, Role: "transaction"},
		{TagID: "card1", Path: "EV/1/card", DataType: "string", Connector: 1, Role: "idTag"},
		{TagID: "start1", Path: "EV/1/start", DataType: "string", Connector: 1, Role: "start", Writable: true},
		{TagID: "stop1", Path: "EV/1/stop", DataType: "bool", Connector: 1, Role: "stop", Writable: true},
		{TagID: "unlock1", Path: "EV/1/unlock", DataType: "bool", Connector: 1, Role: "unlock", Writable: true},
		{TagID: "avail1", Path: "EV/1/available", DataType: "bool", Connector: 1, Role: "availability", Writable: true},
		{TagID: "limit1", Path: "EV/1/limit", DataType: "float", Connector: 1, Role: "limit", Writable: true},
		{TagID: "reset", Path: "EV/reset", DataType: "string", Connector: 0, Role: "reset", Writable: true},
		{TagID: "maxA", Path: "EV/maxCurrent", DataType: "int", Role: "config", Key: "MaxCurrent", Writable: true},
		{TagID: "site", Path: "EV/site", DataType: "string", Role: "config", Key: "SiteCtrlr/Name"},
	}
}

func start(t *testing.T, v ocpp.Version) *harness {
	t.Helper()
	csms := ocpptest.NewRecorder().
		Answer("BootNotification", `{"status":"Accepted","currentTime":"2026-12-09T10:00:00Z","interval":1}`).
		Answer("Heartbeat", `{"currentTime":"2026-12-09T10:00:00Z"}`).
		Answer("StatusNotification", `{}`).
		Answer("MeterValues", `{}`).
		Answer("StartTransaction", `{"idTagInfo":{"status":"Accepted"},"transactionId":42}`).
		Answer("StopTransaction", `{}`).
		Answer("TransactionEvent", `{}`).
		Answer("NotifyReport", `{}`)
	srv, base := ocpptest.CSMS(t, server.WithHandler(v, csms))
	core := &fakeCore{live: make(chan []northbound.Value, 8), refuse: map[string]bool{}, cfg: Config{
		Version: 1, URL: strings.TrimSuffix(base, "/"), Identity: "GW1", OCPP: v.String(), Security: "none",
		Vendor: "ModBee", Model: "Gateway", MeterIntervalS: 1, Connectors: 1, Points: points()}}
	hs := httptest.NewServer(core)
	t.Cleanup(hs.Close)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	t.Cleanup(func() { cancel(); <-ended })
	c := &northbound.Core{URL: hs.URL, Token: "secret", Name: "ocpp-station", HTTP: hs.Client()}
	go func() { defer close(ended); _ = Run(ctx, c, t.Logf) }()
	core.live <- []northbound.Value{
		{ID: "status1", V: "Charging", Q: 192}, {ID: "energy1", V: 2.5, Q: 192}, {ID: "amps1", V: 16.0, Q: 192}, {ID: "limit1", V: 20.0, Q: 192},
		{ID: "tx1", V: false, Q: 192}, {ID: "card1", V: "CARD-7", Q: 192}, {ID: "maxA", V: 32.0, Q: 192}, {ID: "site", V: "Depot", Q: 192},
	}
	return &harness{core: core, csms: csms, srv: srv, ctx: ctx, t: t}
}

// ask sends the station a request as the central system and returns its answer.
// event is the first message of an action the central system received that holds a text, waited for.
func (h *harness) event(t *testing.T, action, holds string) json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(ocpptest.Timeout)
	for {
		for _, m := range h.csms.Received(action) {
			if strings.Contains(string(m), holds) {
				return m
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s holding %s: %d received", action, holds, len(h.csms.Received(action)))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *harness) ask(action, payload string) map[string]any {
	h.t.Helper()
	s := ocpptest.Session(h.t, h.srv, "GW1")
	var resp json.RawMessage
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	if err := s.Call(ctx, action, json.RawMessage(payload), &resp); err != nil {
		h.t.Fatalf("%s: %v", action, err)
	}
	var out map[string]any
	_ = json.Unmarshal(resp, &out)
	return out
}

func TestStationOCPP16(t *testing.T) {
	h := start(t, ocpp.V16)
	if got := h.csms.Wait(t, "BootNotification"); !strings.Contains(string(got), `"chargePointModel":"Gateway"`) {
		t.Fatalf("boot %s", got)
	}
	if got := h.csms.Wait(t, "StatusNotification"); !strings.Contains(string(got), `"Charging"`) {
		t.Fatalf("status %s", got)
	}
	mv := h.csms.Wait(t, "MeterValues")
	if !strings.Contains(string(mv), `"value":"2.5"`) || !strings.Contains(string(mv), `"unit":"kWh"`) || !strings.Contains(string(mv), `"phase":"L1"`) {
		t.Fatalf("meter values %s", mv)
	}
	// The transaction tag turns on: StartTransaction with the idTag tag's card and the energy register in Wh.
	h.core.live <- []northbound.Value{{ID: "tx1", V: true, Q: 192}}
	if got := h.csms.Wait(t, "StartTransaction"); !strings.Contains(string(got), `"idTag":"CARD-7"`) || !strings.Contains(string(got), `"meterStart":2500`) {
		t.Fatalf("start %s", got)
	}
	// The central system's requests are writes of the mapped tags.
	if r := h.ask("RemoteStartTransaction", `{"connectorId":1,"idTag":"CARD-9"}`); r["status"] != "Accepted" || h.core.written(t, "start1") != "CARD-9" {
		t.Fatalf("remote start %v", r)
	}
	stop := h.ask("RemoteStopTransaction", `{"transactionId":42}`)
	for end := time.Now().Add(ocpptest.Timeout); stop["status"] != "Accepted" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		stop = h.ask("RemoteStopTransaction", `{"transactionId":42}`) // the station may not have read the transaction's number yet
	}
	if stop["status"] != "Accepted" || h.core.written(t, "stop1") != true {
		t.Fatalf("remote stop %v", stop)
	}
	if r := h.ask("UnlockConnector", `{"connectorId":1}`); r["status"] != "Unlocked" {
		t.Fatalf("unlock %v", r)
	}
	if r := h.ask("ChangeAvailability", `{"connectorId":1,"type":"Inoperative"}`); r["status"] != "Accepted" || h.core.written(t, "avail1") != false {
		t.Fatalf("availability %v", r)
	}
	if r := h.ask("SetChargingProfile", `{"connectorId":1,"csChargingProfiles":{"chargingProfileId":1,"stackLevel":0,"chargingProfilePurpose":"TxDefaultProfile","chargingProfileKind":"Absolute","chargingSchedule":{"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":13.5}]}}}`); r["status"] != "Accepted" || h.core.written(t, "limit1") != 13.5 {
		t.Fatalf("charging profile %v", r)
	}
	// The central system asks the limit the connector charges at: its limit tag's value now.
	if r := h.ask("GetCompositeSchedule", `{"connectorId":1,"duration":60,"chargingRateUnit":"A"}`); r["status"] != "Accepted" ||
		!strings.Contains(fmt.Sprint(r["chargingSchedule"]), "limit:20") {
		t.Fatalf("composite schedule %v", r)
	}
	if r := h.ask("Reset", `{"type":"Soft"}`); r["status"] != "Accepted" || h.core.written(t, "reset") != "Soft" {
		t.Fatalf("reset %v", r)
	}
	h.core.mu.Lock()
	h.core.refuse["unlock1"] = true
	h.core.writes = nil
	h.core.mu.Unlock()
	if r := h.ask("UnlockConnector", `{"connectorId":1}`); r["status"] != "UnlockFailed" {
		t.Fatalf("a refused unlock %v", r)
	}
	if r := h.ask("UnlockConnector", `{"connectorId":2}`); r["status"] != "NotSupported" {
		t.Fatalf("an unmapped connector's unlock %v", r)
	}
	// Configuration: its own keys and the mapped ones.
	r := h.ask("GetConfiguration", `{}`)
	raw, _ := json.Marshal(r)
	for _, want := range []string{`"key":"HeartbeatInterval","readonly":false,"value":"1"`, `"key":"MaxCurrent","readonly":false,"value":"32"`, `"key":"NumberOfConnectors","readonly":true,"value":"1"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("configuration %s lacks %s", raw, want)
		}
	}
	if r := h.ask("ChangeConfiguration", `{"key":"MaxCurrent","value":"24"}`); r["status"] != "Accepted" || h.core.written(t, "maxA") != "24" {
		t.Fatalf("change configuration %v", r)
	}
	if r := h.ask("ChangeConfiguration", `{"key":"Bogus","value":"1"}`); r["status"] != "NotSupported" {
		t.Fatalf("an unknown key %v", r)
	}
	if r := h.ask("ChangeConfiguration", `{"key":"MeterValueSampleInterval","value":"5"}`); r["status"] != "Accepted" {
		t.Fatalf("meter interval %v", r)
	}
	if r := h.ask("TriggerMessage", `{"requestedMessage":"Heartbeat"}`); r["status"] != "Accepted" {
		t.Fatalf("trigger %v", r)
	}
	h.csms.Wait(t, "Heartbeat")
	// Status reaches core.
	time.Sleep(5500 * time.Millisecond)
	h.core.mu.Lock()
	st := h.core.status
	h.core.mu.Unlock()
	if !st.Connected || st.OCPPVersion != "1.6" || st.Registered != "Accepted" || st.Received < 10 || st.Refused != 1 {
		t.Fatalf("status %+v", st)
	}
}

func TestStationOCPP201(t *testing.T) {
	h := start(t, ocpp.V201)
	if got := h.csms.Wait(t, "BootNotification"); !strings.Contains(string(got), `"vendorName":"ModBee"`) {
		t.Fatalf("boot %s", got)
	}
	// The tag holds a 1.6 word (Charging), which 2.0.1's schema refuses: nothing is sent until it holds a 2.x one.
	h.core.live <- []northbound.Value{{ID: "status1", V: "Occupied", Q: 192}, {ID: "tx1", V: true, Q: 192}}
	if got := h.csms.Wait(t, "StatusNotification"); !strings.Contains(string(got), `"connectorStatus":"Occupied"`) || !strings.Contains(string(got), `"evseId":1`) {
		t.Fatalf("status %s", got)
	}
	// The Started event, wherever it falls: a meter value's Updated event may follow it before this looks.
	ev := h.event(t, "TransactionEvent", `"eventType":"Started"`)
	if !strings.Contains(string(ev), `"idToken":"CARD-7"`) {
		t.Fatalf("transaction %s", ev)
	}
	var started struct {
		TransactionInfo struct {
			TransactionID string `json:"transactionId"`
		} `json:"transactionInfo"`
	}
	_ = json.Unmarshal(ev, &started)
	if r := h.ask("RequestStartTransaction", `{"evseId":1,"remoteStartId":7,"idToken":{"idToken":"CARD-9","type":"Central"}}`); r["status"] != "Accepted" || h.core.written(t, "start1") != "CARD-9" {
		t.Fatalf("request start %v", r)
	}
	if r := h.ask("RequestStopTransaction", `{"transactionId":"`+started.TransactionInfo.TransactionID+`"}`); r["status"] != "Accepted" {
		t.Fatalf("request stop %v", r)
	}
	if r := h.ask("SetChargingProfile", `{"evseId":1,"chargingProfile":{"id":1,"stackLevel":0,"chargingProfilePurpose":"TxDefaultProfile","chargingProfileKind":"Absolute","chargingSchedule":[{"id":1,"startSchedule":"2026-12-09T10:00:00Z","chargingRateUnit":"W","chargingSchedulePeriod":[{"startPeriod":0,"limit":7400}]}]}}`); r["status"] != "Accepted" || h.core.written(t, "limit1") != 7400.0 {
		t.Fatalf("charging profile %v", r)
	}
	r := h.ask("GetVariables", `{"getVariableData":[{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}},{"component":{"name":"SiteCtrlr"},"variable":{"name":"Name"}},{"component":{"name":"X"},"variable":{"name":"Y"}}]}`)
	raw, _ := json.Marshal(r)
	for _, want := range []string{`"attributeStatus":"Accepted","attributeValue":"1"`, `"attributeValue":"Depot"`, `"attributeStatus":"UnknownVariable"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("variables %s lacks %s", raw, want)
		}
	}
	if r := h.ask("SetVariables", `{"setVariableData":[{"attributeValue":"x","component":{"name":"SiteCtrlr"},"variable":{"name":"Name"}}]}`); !strings.Contains(fmtJSON(r), `"Rejected"`) {
		t.Fatalf("a read-only variable %v", r)
	}
	if r := h.ask("GetBaseReport", `{"requestId":5,"reportBase":"FullInventory"}`); r["status"] != "Accepted" {
		t.Fatalf("base report %v", r)
	}
	if got := h.csms.Wait(t, "NotifyReport"); !strings.Contains(string(got), `"name":"HeartbeatInterval"`) || !strings.Contains(string(got), `"requestId":5`) {
		t.Fatalf("report %s", got)
	}
	// What the station does not do is refused as the protocol says.
	s := ocpptest.Session(t, h.srv, "GW1")
	var resp json.RawMessage
	err := s.Call(h.ctx, "CustomerInformation", json.RawMessage(`{"requestId":1,"report":true,"clear":false}`), &resp)
	var ce *ocpp.CallError
	if err == nil || !asCallError(err, &ce) || ce.Code != ocpp.NotSupported {
		t.Fatalf("CustomerInformation: %v", err)
	}
}

func TestStationOCPP21(t *testing.T) {
	h := start(t, ocpp.V21)
	if got := h.csms.Wait(t, "BootNotification"); !strings.Contains(string(got), `"model":"Gateway"`) {
		t.Fatalf("boot %s", got)
	}
	if got := h.csms.Wait(t, "MeterValues"); !strings.Contains(string(got), `"unitOfMeasure":{"unit":"kWh"}`) {
		t.Fatalf("meter values %s", got)
	}
	if r := h.ask("Reset", `{"type":"Immediate"}`); r["status"] != "Accepted" || h.core.written(t, "reset") != "Immediate" {
		t.Fatalf("reset %v", r)
	}
}

func fmtJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func asCallError(err error, target **ocpp.CallError) bool {
	for err != nil {
		if ce, ok := err.(*ocpp.CallError); ok {
			*target = ce
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
