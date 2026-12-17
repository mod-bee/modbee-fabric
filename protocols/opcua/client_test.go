// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

// The client against go-opcua's own server, in process: every security policy, the transports, sign-ins, reverse
// connect, discovery, and the point modes (attributes, filters, events and conditions, methods, history).

import (
	"context"
	"crypto"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uapolicy"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const testNS = "urn:modbee:test"

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// rig is a go-opcua server with a namespace of test nodes: Speed (Double), Arr (Int32[5]), a Calc object with a
// Square method, a Tank with a level alarm, and a historian on Speed.
type rig struct {
	srv  *server.Server
	ns   *server.NodeNameSpace
	url  string
	cond *server.Condition
	hist *server.Historian
}

func (r *rig) id(name string) string { return fmt.Sprintf("ns=%d;s=%s", r.ns.ID(), name) }

func serverIdentities(t *testing.T) []server.Option {
	t.Helper()
	dir := t.TempDir()
	var opts []server.Option
	for _, fam := range []string{"rsa", "nistP256", "nistP384", "curve25519", "brainpoolP256r1", "brainpoolP384r1", "curve448"} {
		var der []byte
		var key crypto.Signer
		var err error
		if fam == "rsa" {
			der, key, err = ApplicationCertificate(dir, "server-rsa", "urn:modbee:test:server")
		} else {
			der, key, err = eccCertificate(dir, "server-"+fam, "urn:modbee:test:server", fam)
		}
		if err != nil {
			t.Fatalf("%s: %v", fam, err)
		}
		opts = append(opts, server.ApplicationIdentity(der, key))
	}
	return opts
}

func newRig(t *testing.T, extra ...server.Option) *rig {
	t.Helper()
	port := freePort(t)
	opts := append([]server.Option{
		server.EndPoint("127.0.0.1", port),
		server.InsecureNoSecurity(),
		server.WithInsecureAcceptUntrustedClientCertificates(),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous),
	}, extra...)
	s, err := server.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{srv: s, url: fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)}
	r.ns = server.NewNodeNameSpace(s, testNS)
	root, _ := s.Namespace(0)
	root.(*server.NodeNameSpace).Objects().AddRef(r.ns.Objects(), id.HasComponent, true)
	rw := server.DataValueFromValue(byte(ua.AccessLevelTypeCurrentRead | ua.AccessLevelTypeCurrentWrite | ua.AccessLevelTypeHistoryRead | ua.AccessLevelTypeHistoryWrite))
	add := func(name string, v any) *server.Node {
		n := server.NewVariableNode(ua.NewStringNodeID(r.ns.ID(), name), name, v)
		_ = n.SetAttribute(ua.AttributeIDAccessLevel, rw)
		_ = n.SetAttribute(ua.AttributeIDUserAccessLevel, rw)
		r.ns.AddNode(n)
		r.ns.Objects().AddRef(n, id.HasComponent, true)
		return n
	}
	add("Speed", 1.5)
	add("Arr", []int32{10, 20, 30, 40, 50})
	calc := server.NewFolderNode(ua.NewStringNodeID(r.ns.ID(), "Calc"), "Calc")
	r.ns.AddNode(calc)
	r.ns.Objects().AddRef(calc, id.HasComponent, true)
	sq := server.NewFolderNode(ua.NewStringNodeID(r.ns.ID(), "Square"), "Square")
	sq.SetNodeClass(ua.NodeClassMethod)
	r.ns.AddNode(sq)
	calc.AddRef(sq, id.HasComponent, true)
	if err := sq.SetMethodArguments(
		[]*ua.Argument{{Name: "n", DataType: ua.NewNumericNodeID(0, id.Int16), ValueRank: -1}},
		[]*ua.Argument{{Name: "square", DataType: ua.NewNumericNodeID(0, id.Int32), ValueRank: -1}},
	); err != nil {
		t.Fatal(err)
	}
	s.RegisterMethod(calc.ID(), sq.ID(), func(_ context.Context, _, _ *ua.NodeID, args []*ua.Variant) ([]*ua.Variant, ua.StatusCode) {
		n, ok := args[0].Value().(int16)
		if !ok {
			return nil, ua.StatusBadTypeMismatch
		}
		return []*ua.Variant{ua.MustVariant(int32(n) * int32(n))}, ua.StatusOK
	})
	tank := server.NewFolderNode(ua.NewStringNodeID(r.ns.ID(), "Tank"), "Tank")
	r.ns.AddNode(tank)
	r.ns.Objects().AddRef(tank, id.HasComponent, true)
	hi, hihi := 80.0, 95.0
	r.cond, err = s.AddCondition(server.ConditionConfig{
		Type: ua.NewNumericNodeID(0, id.ExclusiveLevelAlarmType), NodeID: ua.NewStringNodeID(r.ns.ID(), "Tank.LevelAlarm"),
		Name: "LevelAlarm", Source: tank.ID(), Severity: 700, Message: "Tank level high", Confirmable: true, Shelving: true,
		Limits: server.AlarmLimits{High: &hi, HighHigh: &hihi},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.hist = server.NewHistorian()
	speed := ua.NewStringNodeID(r.ns.ID(), "Speed")
	r.hist.EnableNode(speed, 1000)
	r.hist.EnableEvents(tank.ID(), 100)
	s.SetHistorian(r.hist)
	if err := s.EnableEventHistory(tank.ID(), server.EventHistoryOptions{Writable: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return r
}

func (r *rig) record(t *testing.T, at time.Time, v float64) {
	t.Helper()
	dv := server.DataValueFromValue(v)
	dv.SourceTimestamp, dv.ServerTimestamp = at, at
	dv.EncodingMask |= ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp
	r.hist.RecordValue(ua.NewStringNodeID(r.ns.ID(), "Speed"), dv)
}

func dialT(t *testing.T, p *Protocol, cfg map[string]any) *conn {
	t.Helper()
	b, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := p.Dial(ctx, string(b))
	if err != nil {
		t.Fatalf("dial %s: %v", b, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func item(itemID uint32, address string, w pb.WireType, opts map[string]any) *pb.Item {
	it := &pb.Item{ItemId: itemID, Address: address, WireType: w, Count: 1, BitIndex: -1}
	if opts != nil {
		b, _ := json.Marshal(opts)
		it.OptionsJson = string(b)
	}
	return it
}

func readOne(t *testing.T, c *conn, it *pb.Item) *pb.Value {
	t.Helper()
	if _, err := (&Protocol{}).Validate(it); err != nil {
		t.Fatalf("validate %s %s: %v", it.GetAddress(), it.GetOptionsJson(), err)
	}
	v, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	return v[0]
}

func writeOne(t *testing.T, c *conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func jsonOf(t *testing.T, v *pb.Value) any {
	t.Helper()
	if v.GetQuality() != drv.QualityGood {
		t.Fatalf("bad quality %d", v.GetQuality())
	}
	var out any
	if err := json.Unmarshal([]byte(v.GetJson()), &out); err != nil {
		t.Fatalf("not JSON: %v (%v)", v, err)
	}
	return out
}

// Every security policy go-opcua speaks, signed and encrypted, each with the gateway's certificate of its key family.
func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func pemOf(t *testing.T, k crypto.Signer) ([]byte, error) {
	t.Helper()
	b, err := uapolicy.MarshalPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}), nil
}

func TestEverySecurityPolicyConnects(t *testing.T) {
	var opts []server.Option
	for _, p := range Policies[1:] {
		opts = append(opts, server.EnableSecurity(ua.SecurityPolicyURIPrefix+p, ua.MessageSecurityModeSignAndEncrypt),
			server.EnableSecurity(ua.SecurityPolicyURIPrefix+p, ua.MessageSecurityModeSign))
	}
	r := newRig(t, append(serverIdentities(t), opts...)...)
	p := New(t.TempDir())
	for _, policy := range Policies {
		for _, mode := range []string{"Sign", "SignAndEncrypt"} {
			if policy == "None" && mode == "Sign" {
				continue
			}
			t.Run(policy+"/"+mode, func(t *testing.T) {
				c := dialT(t, p, map[string]any{"endpointUrl": r.url, "securityPolicy": policy, "securityMode": mode})
				if v := readOne(t, c, item(1, r.id("Speed"), pb.WireType_FLOAT64, nil)); v.GetD() != 1.5 {
					t.Fatalf("Speed = %v", v)
				}
			})
		}
	}
}

func TestSignInByIssuedTokenAndAnECCUserCertificate(t *testing.T) {
	dir := t.TempDir()
	userDer, userKey, err := eccCertificate(dir, "user", "urn:modbee:test:user", "nistP256")
	if err != nil {
		t.Fatal(err)
	}
	var gotToken, gotUser []byte
	var mu sync.Mutex
	r := newRig(t, append(serverIdentities(t),
		server.EnableSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableSecurity(ua.SecurityPolicyURIECCNistP256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeIssuedToken), server.EnableAuthMode(ua.UserTokenTypeCertificate),
		server.WithIssuedTokenValidator(func(tok *ua.IssuedIdentityToken) error {
			mu.Lock()
			defer mu.Unlock()
			gotToken = tok.TokenData
			return nil
		}),
		server.WithX509UserValidator(func(der []byte) error {
			mu.Lock()
			defer mu.Unlock()
			gotUser = der
			return nil
		}),
	)...)
	p := New(t.TempDir())
	c := dialT(t, p, map[string]any{"endpointUrl": r.url, "securityPolicy": "Basic256Sha256", "auth": "issuedToken", "issuedToken": "eyJhbGciOi.jwt.token"})
	readOne(t, c, item(1, r.id("Speed"), pb.WireType_FLOAT64, nil))
	kb, _ := pemOf(t, userKey)
	// An ECC user key signs on an ECC endpoint (the user token's signature follows the endpoint's policy).
	c2 := dialT(t, p, map[string]any{"endpointUrl": r.url, "securityPolicy": "ECC_nistP256", "auth": "certificate",
		"userCertificate": string(pemCert(userDer)), "userKey": string(kb)})
	readOne(t, c2, item(1, r.id("Speed"), pb.WireType_FLOAT64, nil))
	mu.Lock()
	defer mu.Unlock()
	if string(gotToken) == "" || !strings.Contains(string(gotToken), "jwt") {
		t.Errorf("the server got token %q", gotToken)
	}
	if string(gotUser) != string(userDer) {
		t.Error("the server did not get the ECC user certificate")
	}
}

// Reads and writes reach other attributes and slices of arrays; a browse path names a node.
func TestAttributesIndexRangesAndBrowsePaths(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	if v := readOne(t, c, item(1, r.id("Speed"), pb.WireType_STRING, map[string]any{"attribute": "DisplayName"})); v.GetS() != "Speed" {
		t.Errorf("DisplayName = %v", v)
	}
	arr := item(2, r.id("Arr"), pb.WireType_JSON, map[string]any{"indexRange": "1:2"})
	if got := jsonOf(t, readOne(t, c, arr)); fmt.Sprint(got) != "[20 30]" {
		t.Errorf("Arr[1:2] = %v", got)
	}
	el := item(3, r.id("Arr"), pb.WireType_INT32, map[string]any{"indexRange": "4"})
	if st := writeOne(t, c, el, int64(99)); !st.GetOk() {
		t.Fatalf("write Arr[4]: %s", st.GetError())
	}
	if got := jsonOf(t, readOne(t, c, item(4, r.id("Arr"), pb.WireType_JSON, nil))); fmt.Sprint(got) != "[10 20 30 40 99]" {
		t.Errorf("Arr after writing [4] = %v", got)
	}
	path := item(5, fmt.Sprintf("path=/%d:%s/%d:Speed", r.ns.ID(), testNS, r.ns.ID()), pb.WireType_FLOAT64, nil)
	if v := readOne(t, c, path); v.GetD() != 1.5 {
		t.Errorf("by browse path: %v", v)
	}
	if v := readOne(t, c, item(6, "path=/0:nowhere", pb.WireType_FLOAT64, nil)); v.GetQuality() == drv.QualityGood {
		t.Errorf("a path to nowhere read %v", v)
	}
}

// An absolute deadband holds back changes smaller than it.
func TestADeadbandFiltersSmallChanges(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	it := item(7, r.id("Speed"), pb.WireType_FLOAT64, map[string]any{"deadbandType": "absolute", "deadband": 10, "samplingIntervalMs": 20})
	got := make(chan float64, 32)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{it}, 50, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v.GetD()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if v := <-got; v != 1.5 {
		t.Fatalf("first value %v", v)
	}
	w := item(8, r.id("Speed"), pb.WireType_FLOAT64, nil)
	writeOne(t, c, w, 2.5) // within the deadband
	time.Sleep(300 * time.Millisecond)
	writeOne(t, c, w, 50.0)
	select {
	case v := <-got:
		if v != 50 {
			t.Fatalf("the change within the deadband was reported: %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the change past the deadband was not reported")
	}
}

// An events point reports the level alarm; acknowledging it by the event's ids is reported back.
func TestConditionsAreReportedAndAcknowledged(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	ev := item(9, "i=2253", pb.WireType_JSON, map[string]any{"mode": "events"})
	got := make(chan map[string]any, 32)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{ev}, 50, func(vs []*pb.Value) {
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
	defer stop()
	if err := r.cond.EvaluateLimits(90); err != nil {
		t.Fatal(err)
	}
	next := func(want func(map[string]any) bool) map[string]any {
		t.Helper()
		for {
			select {
			case m := <-got:
				if want(m) {
					return m
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no such event")
			}
		}
	}
	active := next(func(m map[string]any) bool { return m["active"] == true && m["acked"] == false })
	if active["conditionName"] != "LevelAlarm" || active["severity"] == nil {
		t.Fatalf("event %v", active)
	}
	cmd := map[string]any{"action": "acknowledge", "conditionId": active["conditionId"], "eventId": active["eventId"], "comment": "seen"}
	if st := writeOne(t, c, ev, cmd); !st.GetOk() {
		t.Fatalf("acknowledge: %s", st.GetError())
	}
	acked := next(func(m map[string]any) bool { return m["acked"] == true })
	if acked["comment"] != "seen" {
		t.Errorf("acknowledged without the comment: %v", acked)
	}
	if st := writeOne(t, c, ev, map[string]any{"action": "acknowledge", "conditionId": active["conditionId"], "eventId": "AAAA"}); st.GetOk() {
		t.Error("an unknown event id was acknowledged")
	}
	if st := writeOne(t, c, ev, map[string]any{"action": "timedShelve", "conditionId": active["conditionId"], "shelvingTimeMs": 60000}); !st.GetOk() {
		t.Fatalf("shelve: %s", st.GetError())
	}
	next(func(m map[string]any) bool { return m["suppressedOrShelved"] == true })
	if st := writeOne(t, c, ev, map[string]any{"action": "refresh"}); !st.GetOk() {
		t.Fatalf("refresh: %s", st.GetError())
	}
	next(func(m map[string]any) bool { return m["conditionName"] == "LevelAlarm" })
	if v := readOne(t, c, ev); v.GetQuality() != drv.QualityGood {
		t.Error("a read of an events point is not its last event")
	}
}

// A method point is called with typed arguments; its outputs are its value, also to subscribers.
func TestAMethodPointCallsTheMethod(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	m := item(10, r.id("Square"), pb.WireType_JSON, map[string]any{"mode": "method", "objectId": r.id("Calc")})
	got := make(chan string, 4)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{m}, 100, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v.GetJson()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if v := readOne(t, c, m); v.GetQuality() == drv.QualityGood {
		t.Error("an uncalled method has a value")
	}
	if st := writeOne(t, c, m, []any{float64(12)}); !st.GetOk() {
		t.Fatalf("call: %s", st.GetError())
	}
	if out := jsonOf(t, readOne(t, c, m)); fmt.Sprint(out) != "map[square:144]" {
		t.Errorf("outputs %v", out)
	}
	if s := <-got; s != `{"square":144}` {
		t.Errorf("reported %s", s)
	}
	if st := writeOne(t, c, m, []any{1.0, 2.0}); st.GetOk() || !strings.Contains(st.GetError(), "takes 1 argument") {
		t.Errorf("two arguments: %v", st)
	}
	if st := writeOne(t, c, m, 40000.0); st.GetOk() {
		t.Error("an Int16 argument took 40000")
	}
}

// A history point reads raw, processed and at-time history; samples written to it are inserted, and deleted.
func TestHistoryIsReadUpdatedAndDeleted(t *testing.T) {
	r := newRig(t)
	now := time.Now().Truncate(time.Second)
	for i := range 10 {
		r.record(t, now.Add(time.Duration(i-10)*time.Minute), float64(i))
	}
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None"})
	raw := item(11, r.id("Speed"), pb.WireType_JSON, map[string]any{"mode": "history", "historyWindowS": 3600})
	if got := jsonOf(t, readOne(t, c, raw)).([]any); len(got) != 10 || got[3].(map[string]any)["v"] != 3.0 {
		t.Fatalf("raw history %v", got)
	}
	proc := item(12, r.id("Speed"), pb.WireType_JSON, map[string]any{"mode": "history", "history": "processed", "aggregate": "Maximum",
		"historyWindowS": 3600, "processingIntervalMs": 3600000})
	got := jsonOf(t, readOne(t, c, proc)).([]any)
	if len(got) == 0 || got[0].(map[string]any)["v"] != 9.0 {
		t.Fatalf("processed history %v", got)
	}
	at := item(13, r.id("Speed"), pb.WireType_JSON, map[string]any{"mode": "history", "history": "atTime", "historyWindowS": 600, "processingIntervalMs": 300000})
	if got := jsonOf(t, readOne(t, c, at)).([]any); len(got) < 2 {
		t.Fatalf("at-time history %v", got)
	}
	ins := now.Add(-90 * time.Second).UTC().Format(time.RFC3339)
	if st := writeOne(t, c, raw, []any{map[string]any{"t": ins, "v": 42.0}}); !st.GetOk() {
		t.Fatalf("history update: %s", st.GetError())
	}
	if got := jsonOf(t, readOne(t, c, raw)).([]any); len(got) != 11 {
		t.Fatalf("after the insert %d samples", len(got))
	}
	if st := writeOne(t, c, raw, map[string]any{"deleteFrom": now.Add(-2 * time.Hour).UTC().Format(time.RFC3339), "deleteTo": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339)}); !st.GetOk() {
		t.Fatalf("history delete: %s", st.GetError())
	}
	if got := jsonOf(t, readOne(t, c, raw)).([]any); len(got) >= 11 {
		t.Fatalf("after the delete %d samples", len(got))
	}
}

// A server that dials the gateway (reverse connect) is read like any other.
func TestReverseConnect(t *testing.T) {
	listen := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	r := newRig(t, server.WithReverseConnect("opc.tcp://"+listen))
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "connect": "reverse", "reverseListen": listen})
	if v := readOne(t, c, item(1, r.id("Speed"), pb.WireType_FLOAT64, nil)); v.GetD() != 1.5 {
		t.Fatalf("Speed over reverse connect = %v", v)
	}
}

// A discovery server's registered servers come back as connections to their most secure endpoint.
func TestDiscoverFindsTheServersOfADiscoveryServer(t *testing.T) {
	r := newRig(t, append(serverIdentities(t), server.EnableSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt),
		server.WithLocalDiscoveryServer(), server.ServerName("Test PLC"))...)
	var got []*pb.DiscoveredDevice
	err := New("").Discover(context.Background(), &pb.DiscoverRequest{ConfigJson: `{"discoveryUrl":"` + r.url + `"}`}, func(d *pb.DiscoveredDevice) error {
		got = append(got, d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("nothing found")
	}
	if !strings.Contains(got[0].GetConfigJson(), `"securityPolicy":"Basic256Sha256"`) {
		t.Errorf("found %v", got[0])
	}
}

// A base events point reports any event of a notifier; its event history reads the events kept, and deletes them.
func TestBaseEventsAndEventHistory(t *testing.T) {
	r := newRig(t)
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	tank := r.id("Tank")
	ev := item(14, tank, pb.WireType_JSON, map[string]any{"mode": "events", "events": "base"})
	got := make(chan map[string]any, 8)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{ev}, 50, func(vs []*pb.Value) {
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
	defer stop()
	tankID, _ := ua.ParseNodeID(tank)
	if err := r.srv.EmitBaseEvent(tankID, &server.BaseEvent{EventID: []byte{1, 2, 3}, EventType: ua.NewNumericNodeID(0, id.BaseEventType),
		SourceNode: tankID, SourceName: "Tank", Time: time.Now().UTC(), Message: ua.NewLocalizedText("pump started"), Severity: 300}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m["message"] != "pump started" || m["severity"] != 300.0 || m["eventId"] != "AQID" {
			t.Fatalf("event %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	hist := item(15, tank, pb.WireType_JSON, map[string]any{"mode": "history", "history": "events", "events": "base"})
	evs := jsonOf(t, readOne(t, c, hist)).([]any)
	if len(evs) != 1 || evs[0].(map[string]any)["message"] != "pump started" {
		t.Fatalf("event history %v", evs)
	}
	if st := writeOne(t, c, hist, map[string]any{"deleteEvents": []any{"AQID"}}); !st.GetOk() {
		t.Fatalf("delete events: %s", st.GetError())
	}
	if evs, _ := jsonOf(t, readOne(t, c, hist)).([]any); len(evs) != 0 {
		t.Fatalf("after the delete %v", evs)
	}
}

func TestPointOptionsAreChecked(t *testing.T) {
	for _, o := range []string{`{"mode":"x"}`, `{"attribute":"Colour"}`, `{"indexRange":"a"}`, `{"mode":"method"}`,
		`{"mode":"history","history":"processed","aggregate":"Median"}`, `{"deadbandType":"percent","deadband":200}`} {
		if _, err := (&Protocol{}).Validate(&pb.Item{Address: "i=2258", OptionsJson: o}); err == nil {
			t.Errorf("%s accepted", o)
		}
	}
	for _, a := range []string{"path=/3:Demo/3:Pump", "path=/0:Server"} {
		if _, err := (&Protocol{}).Validate(&pb.Item{Address: a}); err != nil {
			t.Errorf("%s refused: %v", a, err)
		}
	}
	for _, a := range []string{"path=", "path=/Demo", "path=Demo"} {
		if _, err := (&Protocol{}).Validate(&pb.Item{Address: a}); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
}

// A server that takes few operations per call: reads, writes and monitored items go in parts of its advertised size
// (one request of them all is refused whole, Bad_TooManyOperations), and every point is good.
func TestRequestsKeepToTheServersOperationLimits(t *testing.T) {
	r := newRig(t, server.WithOperationLimits(server.OperationalLimits{MaxNodesPerRead: 2, MaxNodesPerWrite: 2, MaxMonitoredItemsPerCall: 2}))
	c := dialT(t, New(""), map[string]any{"endpointUrl": r.url, "securityPolicy": "None", "publishingIntervalMs": 50})
	if c.lim != (limits{read: 2, write: 2, monitor: 2}) {
		t.Fatalf("limits %+v", c.lim)
	}
	var items []*pb.Item
	for i := 0; i < 5; i++ {
		items = append(items, item(uint32(10+i), r.id("Speed"), pb.WireType_FLOAT64, nil))
	}
	vs, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.GetQuality() != drv.QualityGood {
			t.Fatalf("read %d: quality %d", v.GetItemId(), v.GetQuality())
		}
	}
	var writes []*pb.WriteItem
	for _, it := range items {
		writes = append(writes, &pb.WriteItem{Item: it, Value: drv.ToValue(it.GetItemId(), 3.5, 0)})
	}
	sts, err := c.Write(context.Background(), writes)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range sts {
		if !st.GetOk() {
			t.Fatalf("write %d: %s", st.GetItemId(), st.GetError())
		}
	}
	got := make(chan *pb.Value, 32)
	stop, err := c.Subscribe(context.Background(), items, 50, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	seen := map[uint32]bool{}
	for len(seen) < len(items) {
		select {
		case v := <-got:
			if v.GetQuality() != drv.QualityGood {
				t.Fatalf("monitored %d: quality %d", v.GetItemId(), v.GetQuality())
			}
			seen[v.GetItemId()] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("reported %d of %d points", len(seen), len(items))
		}
	}
}
