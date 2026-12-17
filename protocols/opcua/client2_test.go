// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

// Query, triggering links, an events point's own fields, event history written, audit events and the aggregate
// filter, against go-opcua's own server.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func subscribeJSON(t *testing.T, c *conn, items ...*pb.Item) chan map[string]any {
	t.Helper()
	got := make(chan map[string]any, 64)
	stop, err := c.Subscribe(context.Background(), items, 50, func(vs []*pb.Value) {
		for _, v := range vs {
			var m map[string]any
			if json.Unmarshal([]byte(v.GetJson()), &m) == nil {
				got <- m
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return got
}

func nextJSON(t *testing.T, got chan map[string]any, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	for {
		select {
		case m := <-got:
			if ok(m) {
				return m
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no such value")
		}
	}
}

// A query point lists the nodes of a type (and its subtypes), each with the fields asked for.
func TestAQueryPointFindsTheNodesOfAType(t *testing.T) {
	r := newRig(t, server.WithQuery(true))
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	q := item(20, "i=2915", pb.WireType_JSON, map[string]any{"mode": "query", "queryFields": "#BrowseName, #DisplayName"})
	var row map[string]any
	for _, x := range jsonOf(t, readOne(t, c, q)).([]any) {
		if m := x.(map[string]any); m["node"] == r.id("Tank.LevelAlarm") {
			row = m
		}
	}
	if row == nil || row["type"] != "i=9482" || row["values"].(map[string]any)["#DisplayName"] != "LevelAlarm" {
		t.Fatalf("the level alarm (an ExclusiveLevelAlarmType, a subtype) found as %v", row)
	}
	if st := writeOne(t, c, q, 1.0); st.GetOk() {
		t.Error("a query point was written")
	}
}

// A point triggered by another node is sampled and reported only when that node reports (SetTriggering; the trigger,
// not itself a point, gets a monitored item of its own).
func TestATriggeredPointIsReportedWithItsTrigger(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	arr := item(21, r.id("Arr"), pb.WireType_JSON, map[string]any{"triggeredBy": r.id("Speed"), "samplingIntervalMs": 20})
	got := make(chan *pb.Value, 32)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{arr}, 50, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select { // the first values, reported together
	case v := <-got:
		if v.GetQuality() != drv.QualityGood {
			t.Fatalf("the link was refused: %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no first value")
	}
	writeOne(t, c, item(22, r.id("Arr"), pb.WireType_INT32, map[string]any{"indexRange": "0"}), int64(7))
	select {
	case v := <-got:
		t.Fatalf("reported without its trigger: %v", v)
	case <-time.After(700 * time.Millisecond):
	}
	writeOne(t, c, item(23, r.id("Speed"), pb.WireType_FLOAT64, nil), 99.0)
	select {
	case v := <-got:
		if !strings.HasPrefix(v.GetJson(), "[7,") {
			t.Fatalf("reported %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the trigger's change did not report the point")
	}
	bad := item(24, r.id("Arr"), pb.WireType_JSON, map[string]any{"triggeredBy": "ns=9;s=Nowhere"})
	stop2, err := c.Subscribe(context.Background(), []*pb.Item{bad}, 50, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	if v := <-got; v.GetItemId() != 24 || v.GetQuality() != drv.QualityBad {
		t.Fatalf("a link to a node that does not exist: %v", v)
	}
}

// An events point that names its own fields gets them, a custom one too.
func TestAnEventsPointWithItsOwnFields(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	tank := r.id("Tank")
	ev := item(24, tank, pb.WireType_JSON, map[string]any{"mode": "events", "events": "fields", "eventFields": "Message, Severity, Batch"})
	got := subscribeJSON(t, c, ev)
	tankID, _ := ua.ParseNodeID(tank)
	if err := r.srv.EmitBaseEvent(tankID, &server.BaseEvent{EventID: []byte{9}, EventType: ua.NewNumericNodeID(0, id.BaseEventType),
		SourceNode: tankID, SourceName: "Tank", Time: time.Now().UTC(), Message: ua.NewLocalizedText("batch done"), Severity: 400,
		Fields: map[string]*ua.Variant{"Batch": ua.MustVariant("B-7")}}); err != nil {
		t.Fatal(err)
	}
	m := nextJSON(t, got, func(m map[string]any) bool { return m["Message"] == "batch done" })
	if m["Batch"] != "B-7" || m["Severity"] != 400.0 {
		t.Fatalf("fields %v", m)
	}
}

// Events written to an event history are read back from it.
func TestEventsAreInsertedIntoAnEventHistory(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	hist := item(25, r.id("Tank"), pb.WireType_JSON, map[string]any{"mode": "history", "history": "events", "events": "base"})
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	cmd := map[string]any{"insertEvents": []any{map[string]any{"EventId": "AQID", "EventType": "i=2041", "Time": at, "ReceiveTime": at,
		"Message": "written by the gateway", "Severity": 250.0, "SourceName": "Tank", "SourceNode": r.id("Tank")}}}
	if st := writeOne(t, c, hist, cmd); !st.GetOk() {
		t.Fatalf("insert: %s", st.GetError())
	}
	evs := jsonOf(t, readOne(t, c, hist)).([]any)
	if len(evs) != 1 || evs[0].(map[string]any)["message"] != "written by the gateway" {
		t.Fatalf("event history %v", evs)
	}
	cmd = map[string]any{"replaceEvents": []any{map[string]any{"EventId": "AQID", "EventType": "i=2041", "Time": at, "Message": "replaced", "Severity": 250.0}}}
	if st := writeOne(t, c, hist, cmd); !st.GetOk() {
		t.Fatalf("replace: %s", st.GetError())
	}
	if evs := jsonOf(t, readOne(t, c, hist)).([]any); len(evs) != 1 || evs[0].(map[string]any)["message"] != "replaced" {
		t.Fatalf("after the replace %v", evs)
	}
}

// Audit events of the condition methods: who acknowledged, with which comment. Audit events reach a user with the
// SecurityAdmin role only.
func TestAuditEventsOfAlarmCommands(t *testing.T) {
	r := newRig(t, server.WithAuditing(true), server.WithRoleMapper(func(tok ua.IdentityToken) []*ua.NodeID {
		return append(server.DefaultRoleMapper(tok), ua.RoleSecurityAdmin.NodeID())
	}))
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	conds := item(26, "i=2253", pb.WireType_JSON, map[string]any{"mode": "events"})
	audit := item(27, "i=2253", pb.WireType_JSON, map[string]any{"mode": "events", "events": "audit"})
	got := subscribeJSON(t, c, conds, audit)
	if err := r.cond.EvaluateLimits(90); err != nil {
		t.Fatal(err)
	}
	a := nextJSON(t, got, func(m map[string]any) bool { return m["active"] == true && m["acked"] == false })
	if st := writeOne(t, c, conds, map[string]any{"action": "acknowledge", "conditionId": a["conditionId"], "eventId": a["eventId"], "comment": "audited"}); !st.GetOk() {
		t.Fatalf("acknowledge: %s", st.GetError())
	}
	m := nextJSON(t, got, func(m map[string]any) bool { return m["methodId"] != nil && m["comment"] == "audited" })
	if m["status"] != true || m["conditionEventId"] != a["eventId"] {
		t.Fatalf("audit event %v", m)
	}
}

// The aggregate filter goes to the server; go-opcua's server refuses it (BadMonitoredItemFilterUnsupported), which is
// the point's bad quality. opc-plc takes it (rig test).
func TestAnAggregateFilterTheServerRefusesIsABadPoint(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	agg := item(28, r.id("Speed"), pb.WireType_FLOAT64, map[string]any{"aggregateFilter": "Average", "aggregateIntervalMs": 500})
	got := make(chan *pb.Value, 4)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{agg}, 100, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if v := <-got; v.GetQuality() != drv.QualityBad {
		t.Fatalf("an unsupported aggregate filter reported %v", v)
	}
}
