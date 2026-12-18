// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"
)

// fakeCore is gateway-core's side of the server: its internal API and /api/v1/live.
type fakeCore struct {
	t      *testing.T
	mu     sync.Mutex
	tags   []tag
	users  map[string]string // user → role
	pass   string
	writes []map[string]any
	// writeStatus is how core answers a write (0: 200 with the value read back).
	writeStatus int
	live        chan []northbound.Value
	drop        chan struct{} // ends the live stream open now
	config      settings
	alarms      []alarm
	// alarmsGate, when set, holds the next GET /alarms with core's answer of that moment until it closes;
	// alarmsHeld is told when it holds.
	alarmsGate, alarmsHeld chan struct{}
	acks                   []map[string]any
	// ackStatus is how core answers an acknowledgement (0: 200).
	ackStatus int
	// history is each tag's samples, oldest first.
	history map[string][]historyRow
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(northbound.Header) != "secret" {
		http.Error(w, `{"message":"Not this gateway's OPC UA server."}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/api/v1/live":
		f.mu.Unlock()
		defer f.mu.Lock()
		f.serveLive(w, r)
	case "/api/v1/opcua-server/internal/tags":
		reply(f.tags)
	case "/api/v1/opcua-server/internal/config":
		reply(f.config)
	case "/api/v1/opcua-server/internal/alarms":
		answer := append([]alarm(nil), f.alarms...)
		if gate, held := f.alarmsGate, f.alarmsHeld; gate != nil {
			f.alarmsGate, f.alarmsHeld = nil, nil
			f.mu.Unlock()
			held <- struct{}{}
			<-gate
			f.mu.Lock()
		}
		reply(answer)
	case "/api/v1/opcua-server/internal/alarms/ack":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.acks = append(f.acks, in)
		if f.ackStatus != 0 {
			w.WriteHeader(f.ackStatus)
			reply(map[string]any{"message": "refused"})
			return
		}
		for i := range f.alarms {
			if f.alarms[i].ID == in["id"] {
				f.alarms[i].Acked = true
			}
		}
		reply(map[string]any{"acknowledged": 1})
	case "/api/v1/opcua-server/internal/history":
		f.serveHistory(w, r)
	case "/api/v1/opcua-server/internal/users":
		out := []map[string]string{}
		for u, role := range f.users {
			out = append(out, map[string]string{"username": u, "role": role})
		}
		reply(out)
	case "/api/v1/opcua-server/internal/auth":
		var in struct{ Username, Password string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		role, ok := f.users[in.Username]
		reply(map[string]any{"ok": ok && in.Password == f.pass, "role": role})
	case "/api/v1/opcua-server/internal/write":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.writes = append(f.writes, in)
		if f.writeStatus != 0 {
			w.WriteHeader(f.writeStatus)
			reply(map[string]any{"message": "refused"})
			return
		}
		reply(map[string]any{"path": "x", "value": in["value"], "quality": 192})
	default:
		http.NotFound(w, r)
	}
}

// serveHistory answers as core's history does: the samples of one tag between from and to, in order, a page of them.
func (f *fakeCore) serveHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
	to, _ := strconv.ParseInt(q.Get("to"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	var in []historyRow
	for _, row := range f.history[q.Get("tagId")] {
		at, _ := time.Parse(time.RFC3339Nano, row.Time)
		if ms := at.UnixMilli(); ms >= from && ms <= to {
			in = append(in, row)
		}
	}
	if q.Get("order") == "desc" {
		slices.Reverse(in)
	}
	page := in[min(offset, len(in)):min(offset+limit, len(in))]
	_ = json.NewEncoder(w).Encode(map[string]any{"rows": page, "total": len(in)})
}

func (f *fakeCore) serveLive(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx := r.Context()
	if _, msg, err := ws.Read(ctx); err != nil || !strings.Contains(string(msg), `"ids":"*"`) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.drop:
			return
		case vals := <-f.live:
			b, _ := json.Marshal(map[string]any{"type": "values", "values": vals})
			if ws.Write(ctx, websocket.MessageText, b) != nil {
				return
			}
		}
	}
}

type rig struct {
	core   *fakeCore
	srv    *Server
	url    string
	pki    string
	cert   []byte
	key    *rsa.PrivateKey
	server *x509.Certificate
	cancel context.CancelFunc
}

func newRig(t *testing.T) *rig { t.Helper(); return newRigWith(t, false) }

// newRigWith is newRig, with push certificate management when push is set.
func newRigWith(t *testing.T, push bool) *rig {
	t.Helper()
	f := &fakeCore{t: t, pass: "pw", users: map[string]string{"eve": "engineer", "val": "viewer"}, live: make(chan []northbound.Value, 8), drop: make(chan struct{}), tags: []tag{
		{ID: "t1", Path: "Pump/speed", Folder: "Pump", Name: "speed", DataType: "float", Description: "Pump speed", History: true, ReadRoles: allRoles, WriteRoles: writers},
		{ID: "t2", Path: "Pump/running", Folder: "Pump", Name: "running", DataType: "bool", ReadOnly: true, ReadRoles: allRoles},
		{ID: "t3", Path: "count", Folder: "", Name: "count", DataType: "int", ReadRoles: allRoles, WriteRoles: writers},
		{ID: "t4", Path: "Pump/recipe", Folder: "Pump", Name: "recipe", DataType: "json", ReadRoles: allRoles, WriteRoles: writers},
	}, config: settings{Version: 1, Alarms: true, History: true, Auditing: true, Methods: true}}
	hs := httptest.NewServer(f)
	t.Cleanup(hs.Close)
	pki := t.TempDir()
	s, err := New(Config{Port: 0, PKI: pki, Version: "test", Host: "localhost", Logf: t.Logf, Push: push,
		Core: &northbound.Core{URL: hs.URL, Token: "secret", Name: "opcua-server", HTTP: hs.Client()}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	go s.Run(ctx)
	t.Cleanup(func() { cancel(); _ = s.Close() })
	cert, key, err := opcuadrv.ApplicationCertificate(t.TempDir(), "client", "urn:test:scada")
	if err != nil {
		t.Fatal(err)
	}
	own, err := os.ReadFile(filepath.Join(pki, "own", "server.der"))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := x509.ParseCertificate(own)
	if err != nil {
		t.Fatal(err)
	}
	return &rig{core: f, srv: s, url: s.EndpointURL(), pki: pki, cert: cert, key: key, server: sc, cancel: cancel}
}

func (r *rig) connect(t *testing.T, user, pass string) (*opcua.Client, error) {
	t.Helper()
	c, err := opcua.NewClient(r.url,
		opcua.SecurityPolicy("Basic256Sha256"), opcua.SecurityModeString("SignAndEncrypt"),
		opcua.Certificate(r.cert), opcua.PrivateKey(r.key), opcua.TrustedCertificates(r.server),
		opcua.AuthUsername(user, pass), opcua.SecurityFromEndpoint(r.endpoint(t), ua.UserTokenTypeUserName),
		opcua.ApplicationName("Acme SCADA"), opcua.AutoReconnect(false), opcua.DialTimeout(10*time.Second))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c, nil
}

func (r *rig) endpoint(t *testing.T) *ua.EndpointDescription {
	t.Helper()
	for _, e := range r.srv.srv.Endpoints() {
		if e.SecurityPolicyURI == ua.SecurityPolicyURIBasic256Sha256 {
			return e
		}
	}
	t.Fatal("no Basic256Sha256 endpoint")
	return nil
}

// trust moves the refused client certificate to trusted/certs, as core does when an administrator trusts it.
func (r *rig) trust(t *testing.T) {
	t.Helper()
	rejected := filepath.Join(r.pki, "rejected")
	entries, err := os.ReadDir(rejected)
	if err != nil || len(entries) != 1 {
		t.Fatalf("one refused certificate filed: %v %v", entries, err)
	}
	name := entries[0].Name()
	if !strings.HasPrefix(name, "ModBee Gateway ") || !strings.HasSuffix(name, ").der") {
		t.Fatalf("the file is named by its CN and thumbprint: %q", name)
	}
	if err := os.MkdirAll(filepath.Join(r.pki, "trusted", "certs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(rejected, name), filepath.Join(r.pki, "trusted", "certs", name)); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) trusted(t *testing.T, user string) *opcua.Client {
	t.Helper()
	if _, err := r.connect(t, user, "pw"); err == nil {
		t.Fatal("a client was let in before its certificate was trusted")
	}
	r.trust(t)
	c, err := r.connect(t, user, "pw")
	if err != nil {
		t.Fatalf("a trusted client: %v", err)
	}
	return c
}

var (
	allRoles = []string{"admin", "engineer", "viewer"}
	writers  = []string{"admin", "engineer"}
)

func node(r *rig, path string) *ua.NodeID { return ua.NewStringNodeID(r.srv.Namespace(), path) }

func TestServer_TrustSignInAndAddressSpace(t *testing.T) {
	r := newRig(t)
	if r.srv.Namespace() != 1 {
		t.Fatalf("the gateway's namespace is %d, the documented NodeIds say ns=1", r.srv.Namespace())
	}
	c := r.trusted(t, "eve")
	if _, err := r.connect(t, "eve", "wrong"); err == nil {
		t.Fatal("a wrong password signed in")
	}
	if _, err := r.connect(t, "nobody", "pw"); err == nil {
		t.Fatal("a user core does not know signed in")
	}
	ctx := context.Background()
	// Browsed as a client does: from the standard Objects folder.
	objs, err := c.Node(ua.NewNumericNodeID(0, id.ObjectsFolder)).Children(ctx, id.Organizes, ua.NodeClassObject)
	found := false
	for _, o := range objs {
		if o.ID.String() == "ns=1;s=Gateway" {
			found = true
		}
	}
	if err != nil || !found {
		t.Fatalf("Objects ▸ Gateway: %v %v", objs, err)
	}
	if res, err := c.Node(ua.NewNumericNodeID(0, id.ObjectsFolder)).TranslateBrowsePathInNamespaceToNodeID(ctx, 1, "Gateway.Pump.speed"); err != nil || res.String() != "ns=1;s=Pump/speed" {
		t.Fatalf("the browse path Objects/Gateway/Pump/speed: %v %v", res, err)
	}
	children, err := c.Node(ua.NewStringNodeID(1, "Pump/")).Children(ctx, 0, ua.NodeClassVariable)
	if err != nil || len(children) != 3 {
		t.Fatalf("Gateway/Pump holds speed, running and recipe: %v %v", children, err)
	}
	if bn, err := c.Node(node(r, "Pump/speed")).BrowseName(ctx); err != nil || bn.Name != "speed" {
		t.Fatalf("browse name %v %v", bn, err)
	}
	dv, err := c.ReadValue(ctx, node(r, "Pump/speed"))
	if err != nil || dv.Status != ua.StatusUncertainInitialValue {
		t.Fatalf("no live value yet is Uncertain_InitialValue: %v %v", dv, err)
	}
	attrs, err := c.Node(node(r, "count")).Attributes(ctx, ua.AttributeIDDataType)
	if err != nil || attrs[0].Value.NodeID().IntID() != 8 { // Int64
		t.Fatalf("an int tag is an Int64: %v %v", attrs, err)
	}
}

func TestServer_LiveValuesAndSubscriptions(t *testing.T) {
	r := newRig(t)
	c := r.trusted(t, "val")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	notes := make(chan *opcua.PublishNotificationData, 16)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 100 * time.Millisecond}, notes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, opcua.NewMonitoredItemCreateRequestWithDefaults(node(r, "Pump/speed"), ua.AttributeIDValue, 1)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	r.core.live <- []northbound.Value{{ID: "t1", V: 12.5, Q: 192, T: now}, {ID: "t2", V: true, Q: 522, T: now}, {ID: "t4", V: map[string]any{"a": 1.0}, Q: 192, T: now}}
	// One notification may carry the initial value and the new one.
	told := func(n *opcua.PublishNotificationData) bool {
		dc, ok := n.Value.(*ua.DataChangeNotification)
		if !ok {
			return false
		}
		for _, it := range dc.MonitoredItems {
			if it.Value != nil && it.Value.Value != nil && it.Value.Value.Value() == 12.5 && it.Value.Status == ua.StatusOK {
				return true
			}
		}
		return false
	}
	for done := false; !done; {
		select {
		case <-ctx.Done():
			t.Fatal("the subscription was not told the new value")
		case n := <-notes:
			done = told(n)
		}
	}
	dv, err := c.ReadValue(ctx, node(r, "Pump/running"))
	if err != nil || dv.Status != ua.StatusBadNotConnected || dv.Value.Value() != true {
		t.Fatalf("quality 522 reads as Bad_NotConnected with its value: %v %v", dv, err)
	}
	dv, err = c.ReadValue(ctx, node(r, "Pump/recipe"))
	if err != nil || dv.Value.Value() != `{"a":1}` {
		t.Fatalf("a json tag reads as its JSON text: %v %v", dv, err)
	}
}

func writeStatus(t *testing.T, c *opcua.Client, nid *ua.NodeID, v any) ua.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := c.WriteValue(ctx, nid, &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(v)})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestServer_Writes(t *testing.T) {
	r := newRig(t)
	eng := r.trusted(t, "eve")
	if st := writeStatus(t, eng, node(r, "Pump/speed"), 42.0); st != ua.StatusOK {
		t.Fatalf("an engineer writes: %v", st)
	}
	r.core.mu.Lock()
	got := r.core.writes[0]
	r.core.mu.Unlock()
	if got["tagId"] != "t1" || got["value"] != 42.0 || got["user"] != "eve" || got["client"] != "Acme SCADA" {
		t.Fatalf("core's write path gets the tag, value, user and client: %v", got)
	}
	ctx := context.Background()
	if dv, err := eng.ReadValue(ctx, node(r, "Pump/speed")); err != nil || dv.Value.Value() != 42.0 || dv.Status != ua.StatusOK {
		t.Fatalf("the value read back is served: %v %v", dv, err)
	}
	if st := writeStatus(t, eng, node(r, "count"), int64(7)); st != ua.StatusOK {
		t.Fatalf("an int tag takes an Int64: %v", st)
	}
	if st := writeStatus(t, eng, node(r, "count"), int32(7)); st != ua.StatusBadTypeMismatch {
		t.Fatalf("an int tag (Int64) refuses an Int32, which is not its DataType nor a subtype of it: %v", st)
	}
	if st := writeStatus(t, eng, node(r, "Pump/recipe"), `{"b":[1,2]}`); st != ua.StatusOK {
		t.Fatalf("a json tag takes its JSON text: %v", st)
	}
	r.core.mu.Lock()
	recipe := r.core.writes[len(r.core.writes)-1]["value"]
	r.core.mu.Unlock()
	if m, ok := recipe.(map[string]any); !ok || len(m["b"].([]any)) != 2 {
		t.Fatalf("core gets the JSON decoded: %#v", recipe)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel2()
	for _, c := range []struct {
		dv   *ua.DataValue
		want ua.StatusCode
	}{
		{&ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode, Value: ua.MustVariant(3.0), Status: ua.StatusOK}, ua.StatusOK},
		{&ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode, Value: ua.MustVariant(3.0), Status: ua.StatusUncertain}, ua.StatusBadWriteNotSupported},
		{&ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueSourceTimestamp, Value: ua.MustVariant(3.0), SourceTimestamp: time.Now()}, ua.StatusBadWriteNotSupported},
	} {
		if st, err := eng.WriteValue(ctx2, node(r, "Pump/speed"), c.dv); err != nil || st != c.want {
			t.Fatalf("a write with mask %#x status %v: %v %v, want %v", c.dv.EncodingMask, c.dv.Status, st, err, c.want)
		}
	}
	if st := writeStatus(t, eng, node(r, "Pump/speed"), "fast"); st != ua.StatusBadTypeMismatch {
		t.Fatalf("a string to a float tag: %v", st)
	}
	if st := writeStatus(t, eng, node(r, "Pump/running"), true); st != ua.StatusBadNotWritable {
		t.Fatalf("a read-only tag: %v", st)
	}
	for code, want := range map[int]ua.StatusCode{http.StatusBadRequest: ua.StatusBadOutOfRange, http.StatusForbidden: ua.StatusBadUserAccessDenied, http.StatusBadGateway: ua.StatusBadCommunicationError} {
		r.core.mu.Lock()
		r.core.writeStatus = code
		r.core.mu.Unlock()
		if st := writeStatus(t, eng, node(r, "Pump/speed"), 1.0); st != want {
			t.Fatalf("core answering %d: %v, want %v", code, st, want)
		}
	}
}

func TestServer_ViewerReadsOnly(t *testing.T) {
	r := newRig(t)
	v := r.trusted(t, "val")
	if st := writeStatus(t, v, node(r, "Pump/speed"), 1.0); st != ua.StatusBadUserAccessDenied {
		t.Fatalf("a viewer writes: %v", st)
	}
	r.core.mu.Lock()
	n := len(r.core.writes)
	r.core.mu.Unlock()
	if n != 0 {
		t.Fatal("a viewer's write reached core")
	}
}

func TestServer_UserChangesEndSessions(t *testing.T) {
	r := newRig(t)
	c := r.trusted(t, "eve")
	r.core.mu.Lock()
	r.core.users["eve"] = "viewer"
	r.core.mu.Unlock()
	if err := r.srv.syncUsers(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := c.ReadValue(context.Background(), node(r, "count"))
	if err == nil || !(errors.Is(err, ua.StatusBadSessionIDInvalid) || errors.Is(err, ua.StatusBadSessionClosed)) {
		t.Fatalf("the session of a user given another role is ended: %v", err)
	}
	c2, err := r.connect(t, "eve", "pw")
	if err != nil {
		t.Fatalf("signing in again: %v", err)
	}
	if st := writeStatus(t, c2, node(r, "Pump/speed"), 1.0); st != ua.StatusBadUserAccessDenied {
		t.Fatalf("now a viewer: %v", st)
	}
}

func TestServer_TagChanges(t *testing.T) {
	r := newRig(t)
	r.core.mu.Lock()
	r.core.tags = append(r.core.tags[1:], tag{ID: "t5", Path: "Tank/level", Folder: "Tank", Name: "level", DataType: "float"})
	r.core.tags[0].ReadOnly = false
	r.core.mu.Unlock()
	if err := r.srv.syncTags(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.srv.ns.Node(node(r, "Pump/speed")) != nil {
		t.Fatal("a removed tag is still served")
	}
	if r.srv.ns.Node(node(r, "Tank/level")) == nil || r.srv.ns.Node(ua.NewStringNodeID(1, "Tank/")) == nil {
		t.Fatal("a new tag and its folder are not served")
	}
	if !r.srv.ns.Node(node(r, "Pump/running")).Access(ua.AccessLevelTypeCurrentWrite) {
		t.Fatal("a tag made writable is still read-only")
	}
	if r.srv.TagCount() != 4 {
		t.Fatalf("%d tags", r.srv.TagCount())
	}
}

func TestValues(t *testing.T) {
	if statusOf(192) != ua.StatusGood || statusOf(516) != ua.StatusBadOutOfService || statusOf(257) != ua.StatusUncertainLastUsableValue || statusOf(0) != ua.StatusBad {
		t.Fatal("quality mapping")
	}
	if variantOf("int", 3.9).Value() != int64(3) || variantOf("bool", 1.0).Value() != true || variantOf("string", "x").Value() != "x" || variantOf("float", "x") != nil {
		t.Fatal("live values as their DataType")
	}
	if v, ok := fromVariant("int", ua.MustVariant(uint8(4))); !ok || v != int64(4) {
		t.Fatal("an integer of any width to an int tag")
	}
	if _, ok := fromVariant("bool", ua.MustVariant(int32(1))); ok {
		t.Fatal("a number to a bool tag")
	}
	if v, ok := fromVariant("array", ua.MustVariant("not json")); !ok || v != "not json" {
		t.Fatal("text that is not JSON goes to an array tag as it is")
	}
}

// A setting that changes a monitored variable's attributes (history off: Historizing and AccessLevel) notifies its
// monitored items, whose access checks read the tag's roles: the server keeps answering.
func TestServer_SettingsChangeOnAMonitoredTag(t *testing.T) {
	r := newRig(t)
	c := r.trusted(t, "eve")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	notes := make(chan *opcua.PublishNotificationData, 64)
	sub, err := c.Subscribe(ctx, &opcua.SubscriptionParameters{Interval: 100 * time.Millisecond}, notes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, opcua.NewMonitoredItemCreateRequestWithDefaults(node(r, "Pump/speed"), ua.AttributeIDValue, 1)); err != nil {
		t.Fatal(err)
	}
	r.core.live <- []northbound.Value{{ID: "t1", V: 33.25, Q: 192, T: time.Now().UnixMilli()}}
	r.core.mu.Lock()
	r.core.config = settings{Version: 2, Alarms: true, History: false, Auditing: true, Methods: true}
	r.core.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); r.srv.settings().Version != 2; {
		if time.Now().After(end) {
			t.Fatal("the settings were not taken")
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.core.live <- []northbound.Value{{ID: "t1", V: 33.25, Q: 522, T: time.Now().UnixMilli()}}
	for end := time.Now().Add(5 * time.Second); ; {
		rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
		dv, err := c.ReadValue(rctx, node(r, "Pump/speed"))
		rcancel()
		if err != nil {
			t.Fatalf("the server stopped answering after the settings changed: %v", err)
		}
		if dv.Status == ua.StatusBadNotConnected {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the new quality was not served: %v", dv.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
