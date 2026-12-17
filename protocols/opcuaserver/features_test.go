// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-opcua/ua"
)

func (r *rig) condition(t *testing.T, key string, ok func(active, acked bool) bool) {
	t.Helper()
	nid := ua.NewStringNodeID(r.srv.Namespace(), "alarm/"+key)
	for end := time.Now().Add(5 * time.Second); ; {
		if c, found := r.srv.srv.Condition(nid); found {
			if st := c.State(); ok(st.Active, st.Acked) {
				return
			}
		}
		if time.Now().After(end) {
			t.Fatalf("the condition %s never reached the state", key)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// holdAlarms holds the server's next GET /alarms with core's answer of that moment, and returns once it does; closing
// the channel it returns lets the answer go.
func (r *rig) holdAlarms(t *testing.T) chan struct{} {
	t.Helper()
	gate, held := make(chan struct{}), make(chan struct{})
	r.core.mu.Lock()
	r.core.alarmsGate, r.core.alarmsHeld = gate, held
	r.core.mu.Unlock()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not ask core for the alarms")
	}
	return gate
}

func TestServer_AnAcknowledgementOutlivesAnAnswerCoreGaveBeforeIt(t *testing.T) {
	r := newRig(t)
	r.core.mu.Lock()
	r.core.alarms = []alarm{{ID: "a1", TagID: "t1", RuleID: "r1", Name: "Speed high", Message: "Pump speed high", Priority: 3, AckRequired: true, Active: true}}
	r.core.mu.Unlock()
	r.condition(t, "t1/r1", func(active, acked bool) bool { return active && !acked })
	nid := ua.NewStringNodeID(r.srv.Namespace(), "alarm/t1/r1")
	c, _ := r.srv.srv.Condition(nid)
	eng := r.trusted(t, "eve")
	// Core answers "not acknowledged", then takes the acknowledgement, then the answer reaches the server.
	before := r.holdAlarms(t)
	if err := eng.Acknowledge(context.Background(), nid, c.State().EventID, "checked the pump"); err != nil {
		t.Fatalf("an engineer acknowledges: %v", err)
	}
	close(before)
	// The next answer is held so that the state is seen between the two.
	next := r.holdAlarms(t)
	defer close(next)
	if st := c.State(); !st.Active || !st.Acked {
		t.Fatalf("an answer core gave before it took the acknowledgement made the alarm unacknowledged again: %+v", st)
	}
}

func TestServer_AlarmsAndConditions(t *testing.T) {
	r := newRig(t)
	r.core.mu.Lock()
	r.core.alarms = []alarm{{ID: "a1", TagID: "t1", RuleID: "r1", Name: "Speed high", Message: "Pump speed high", Priority: 3, AckRequired: true, Active: true}}
	r.core.mu.Unlock()
	r.condition(t, "t1/r1", func(active, acked bool) bool { return active && !acked })
	nid := ua.NewStringNodeID(r.srv.Namespace(), "alarm/t1/r1")
	c, _ := r.srv.srv.Condition(nid)
	if c.Source().String() != node(r, "Pump/speed").String() || c.State().Severity != 700 {
		t.Fatalf("the condition is on the tag's variable with the priority as its severity: %v %d", c.Source(), c.State().Severity)
	}

	viewer := r.trusted(t, "val")
	ctx := context.Background()
	if err := viewer.Acknowledge(ctx, nid, c.State().EventID, "seen"); err == nil {
		t.Fatal("a viewer acknowledged an alarm")
	}
	eng, err := r.connect(t, "eve", "pw")
	if err != nil {
		t.Fatal(err)
	}
	first := c.State().EventID
	if err := eng.Acknowledge(ctx, nid, first, "checked the pump"); err != nil {
		t.Fatalf("an engineer acknowledges: %v", err)
	}
	r.core.mu.Lock()
	acks := r.core.acks
	r.core.mu.Unlock()
	if len(acks) != 1 || acks[0]["id"] != "a1" || acks[0]["user"] != "eve" || acks[0]["note"] != "checked the pump" || acks[0]["client"] != "Acme SCADA" {
		t.Fatalf("the acknowledgement is the gateway's, as eve, with her note: %v", acks)
	}
	r.condition(t, "t1/r1", func(active, acked bool) bool { return active && acked })
	// Acknowledged already, with the EventId it was acknowledged with: refused, and core is not asked again.
	if err := eng.Acknowledge(ctx, nid, first, "again"); err == nil {
		t.Fatal("an acknowledged alarm was acknowledged again")
	}
	r.core.mu.Lock()
	acks = r.core.acks
	r.core.mu.Unlock()
	if len(acks) != 1 {
		t.Fatalf("core was asked to acknowledge again: %v", acks)
	}

	// A note the alarm asks for and is not given: core refuses, the client is told.
	r.core.mu.Lock()
	r.core.alarms = append(r.core.alarms, alarm{ID: "a2", TagID: "t3", RuleID: "r2", Name: "Count", Priority: 4, AckRequired: true, RequireAckNote: true, Active: true})
	r.core.ackStatus = 400
	r.core.mu.Unlock()
	r.condition(t, "t3/r2", func(active, acked bool) bool { return active && !acked })
	c2, _ := r.srv.srv.Condition(ua.NewStringNodeID(r.srv.Namespace(), "alarm/t3/r2"))
	if err := eng.Acknowledge(ctx, c2.NodeID(), c2.State().EventID, ""); err == nil {
		t.Fatal("an acknowledgement core refused was taken")
	}

	// The gateway clears the first alarm (resolved) and drops the second rule.
	r.core.mu.Lock()
	r.core.alarms = []alarm{{TagID: "t1", RuleID: "r1", Name: "Speed high", Priority: 3, AckRequired: true}}
	r.core.mu.Unlock()
	r.condition(t, "t1/r1", func(active, acked bool) bool { return !active && acked })
	for end := time.Now().Add(5 * time.Second); ; {
		if _, found := r.srv.srv.Condition(c2.NodeID()); !found {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the condition of a rule that is gone stays")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Alarms off: no condition is served.
	r.core.mu.Lock()
	r.core.config.Version++
	r.core.config.Alarms = false
	r.core.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); len(r.srv.srv.Conditions()) > 0; {
		if time.Now().After(end) {
			t.Fatal("conditions are served with alarms off")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServer_HistoryRead(t *testing.T) {
	r := newRig(t)
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	r.core.mu.Lock()
	r.core.history = map[string][]historyRow{"t1": {}}
	for i := range 5 {
		v := any(float64(10 * (i + 1)))
		r.core.history["t1"] = append(r.core.history["t1"], historyRow{Time: base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano), Value: &v, Quality: 192})
	}
	r.core.mu.Unlock()
	c := r.trusted(t, "val")
	ctx := context.Background()

	// Raw, two per response, then the rest with the continuation point.
	details := &ua.ReadRawModifiedDetails{StartTime: base, EndTime: base.Add(time.Hour), NumValuesPerNode: 2}
	res, err := c.HistoryReadRawModified(ctx, []*ua.HistoryReadValueID{{NodeID: node(r, "Pump/speed")}}, details)
	if err != nil || len(res.Results) != 1 {
		t.Fatalf("raw: %v", err)
	}
	var got []float64
	for {
		hr := res.Results[0]
		if hr.StatusCode&0x80000000 != 0 {
			t.Fatalf("raw: %v", hr.StatusCode)
		}
		for _, dv := range hr.HistoryData.Value.(*ua.HistoryData).DataValues {
			got = append(got, dv.Value.Float())
		}
		if len(hr.ContinuationPoint) == 0 {
			break
		}
		res, err = c.HistoryReadRawModified(ctx, []*ua.HistoryReadValueID{{NodeID: node(r, "Pump/speed"), ContinuationPoint: hr.ContinuationPoint}}, details)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 5 || got[0] != 10 || got[4] != 50 {
		t.Fatalf("raw reads every sample in order: %v", got)
	}

	// At a time between two samples: interpolated.
	at, err := c.HistoryReadAtTime(ctx, []*ua.HistoryReadValueID{{NodeID: node(r, "Pump/speed")}}, &ua.ReadAtTimeDetails{ReqTimes: []time.Time{base.Add(90 * time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if dvs := at.Results[0].HistoryData.Value.(*ua.HistoryData).DataValues; len(dvs) != 1 || dvs[0].Value.Float() != 25 {
		t.Fatalf("at time: %v", at.Results[0])
	}

	// Processed: the average of each two minutes.
	pr, err := c.HistoryReadProcessed(ctx, []*ua.HistoryReadValueID{{NodeID: node(r, "Pump/speed")}}, &ua.ReadProcessedDetails{
		StartTime: base, EndTime: base.Add(4 * time.Minute), ProcessingInterval: 120_000,
		AggregateType: []*ua.NodeID{ua.NewNumericNodeID(0, 2342)}, // AggregateFunction_Average
	})
	if err != nil {
		t.Fatal(err)
	}
	if dvs := pr.Results[0].HistoryData.Value.(*ua.HistoryData).DataValues; len(dvs) != 2 || dvs[0].Value.Float() != 15 || dvs[1].Value.Float() != 35 {
		t.Fatalf("processed: %v", pr.Results[0].HistoryData.Value)
	}

	// A tag the gateway keeps no history of.
	no, err := c.HistoryReadRawModified(ctx, []*ua.HistoryReadValueID{{NodeID: node(r, "count")}}, details)
	if err != nil {
		t.Fatal(err)
	}
	if st := no.Results[0].StatusCode; st != ua.StatusBadHistoryOperationUnsupported && st != ua.StatusBadNotReadable && st != ua.StatusBadHistoryOperationInvalid {
		t.Fatalf("a tag without history: %v", st)
	}
}

func TestServer_RolesPerNode(t *testing.T) {
	r := newRig(t)
	r.core.mu.Lock()
	r.core.tags[2].ReadRoles = writers            // count: not for a viewer
	r.core.tags[3].WriteRoles = []string{"admin"} // recipe: written by an administrator only
	r.core.mu.Unlock()
	r.srv.cfg.Logf("tags: %v", r.srv.syncTags(context.Background()))
	viewer := r.trusted(t, "val")
	ctx := context.Background()
	rd, err := viewer.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: node(r, "count"), AttributeID: ua.AttributeIDValue}, {NodeID: node(r, "Pump/speed"), AttributeID: ua.AttributeIDValue}}})
	if err != nil {
		t.Fatal(err)
	}
	if rd.Results[0].Status != ua.StatusBadUserAccessDenied || rd.Results[1].Status == ua.StatusBadUserAccessDenied {
		t.Fatalf("a viewer reads only what the tags' read roles let them: %v %v", rd.Results[0].Status, rd.Results[1].Status)
	}
	eng, err := r.connect(t, "eve", "pw")
	if err != nil {
		t.Fatal(err)
	}
	wr, err := eng.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{NodeID: node(r, "Pump/recipe"), AttributeID: ua.AttributeIDValue,
		Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(`{"a":1}`)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if wr.Results[0] != ua.StatusBadUserAccessDenied {
		t.Fatalf("an engineer writes a tag only administrators write: %v", wr.Results[0])
	}
	ual, err := eng.Read(ctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: node(r, "Pump/recipe"), AttributeID: ua.AttributeIDUserAccessLevel}, {NodeID: node(r, "count"), AttributeID: ua.AttributeIDUserAccessLevel}}})
	if err != nil {
		t.Fatal(err)
	}
	if b := ual.Results[0].Value.Value().(uint8); b&uint8(ua.AccessLevelTypeCurrentWrite) != 0 {
		t.Fatalf("the engineer's UserAccessLevel of recipe has no write: %b", b)
	}
	if b := ual.Results[1].Value.Value().(uint8); b&uint8(ua.AccessLevelTypeCurrentWrite) == 0 {
		t.Fatalf("the engineer's UserAccessLevel of count has write: %b", b)
	}
}

func TestServer_WriteWithReason(t *testing.T) {
	r := newRig(t)
	eng := r.trusted(t, "eve")
	ctx := context.Background()
	call := func(path string, v any, reason string) ua.StatusCode {
		res, err := eng.Call(ctx, &ua.CallMethodRequest{ObjectID: ua.NewStringNodeID(r.srv.Namespace(), "Gateway"), MethodID: r.srv.writeMethodID(),
			InputArguments: []*ua.Variant{ua.MustVariant(node(r, path)), ua.MustVariant(v), ua.MustVariant(reason)}})
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	if st := call("count", int32(7), "shift change"); st != ua.StatusOK {
		t.Fatalf("WriteWithReason: %v", st)
	}
	r.core.mu.Lock()
	writes := r.core.writes
	r.core.mu.Unlock()
	if len(writes) != 1 || writes[0]["tagId"] != "t3" || writes[0]["reason"] != "shift change" || writes[0]["user"] != "eve" {
		t.Fatalf("the write reached core with its reason: %v", writes)
	}
	if st := call("count", int32(7), " "); st != ua.StatusBadInvalidArgument {
		t.Fatalf("a write without a reason: %v", st)
	}
	if st := call("Pump/running", true, "test"); st != ua.StatusBadNotWritable {
		t.Fatalf("a read-only tag: %v", st)
	}

	// Methods off: the method goes.
	r.core.mu.Lock()
	r.core.config.Version++
	r.core.config.Methods = false
	r.core.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); r.srv.srv.Node(r.srv.writeMethodID()) != nil; {
		if time.Now().After(end) {
			t.Fatal("the method stays with methods off")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServer_PubSubSignsInToTheBroker(t *testing.T) {
	r := newRig(t)
	broker, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	r.core.mu.Lock()
	r.core.config.Version++
	r.core.config.PubSub = pubsubSettings{Enabled: true, Transport: pubsubMQTTJSON, Address: "mqtt://" + broker.Addr().String(), Topic: "plant/gw",
		Username: "kit-user", Password: "kit-pass", IntervalMs: 50, PublisherID: 7, Tags: []pubsubTag{{ID: "t1", Path: "Pump/speed", DataType: "float"}}}
	r.core.mu.Unlock()
	conn, err := broker.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 512)
	got := []byte{}
	for !bytes.Contains(got, []byte("kit-pass")) {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("the CONNECT carries the broker's user name and password: %q %v", got, err)
		}
		got = append(got, buf[:n]...)
	}
	if got[0]>>4 != 1 || !bytes.Contains(got, []byte("kit-user")) {
		t.Fatalf("not an MQTT CONNECT with the user name: %q", got)
	}
}

func TestServer_PubSubPublisher(t *testing.T) {
	r := newRig(t)
	sink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	r.core.live <- []northbound.Value{{ID: "t1", V: 33.25, Q: 192, T: time.Now().UnixMilli()}}
	r.core.mu.Lock()
	r.core.config.Version++
	r.core.config.PubSub = pubsubSettings{Enabled: true, Transport: pubsubUDP, Address: "opc.udp://" + sink.LocalAddr().String(), IntervalMs: 50, PublisherID: 7,
		Tags: []pubsubTag{{ID: "t1", Path: "Pump/speed", DataType: "float"}}}
	r.core.mu.Unlock()
	want := make([]byte, 8)
	binary.LittleEndian.PutUint64(want, math.Float64bits(33.25))
	buf := make([]byte, 2048)
	_ = sink.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		n, _, err := sink.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("no NetworkMessage with the live value: %v", err)
		}
		if bytes.Contains(buf[:n], want) {
			break
		}
	}
	// Off: no more messages.
	r.core.mu.Lock()
	r.core.config.Version++
	r.core.config.PubSub.Enabled = false
	r.core.mu.Unlock()
	time.Sleep(1500 * time.Millisecond)
	for {
		_ = sink.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, _, err := sink.ReadFromUDP(buf); err != nil {
			break
		}
	}
	_ = sink.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := sink.ReadFromUDP(buf); err == nil {
		t.Fatal("the publisher still sends with PubSub off")
	}
}
