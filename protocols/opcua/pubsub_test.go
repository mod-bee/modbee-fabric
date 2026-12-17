// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-opcua/pubsub"
	"github.com/otfabric/go-opcua/pubsub/security"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// publish starts a go-opcua publisher of Counter (UInt32) and Temp (Double) as publisher 100, writer group 7,
// DataSetWriter 3, over UDP to url; secured when ks is set.
func publish(t *testing.T, url string, ks security.KeySource) *pubsub.MemoryDataSource {
	t.Helper()
	values := pubsub.NewMemoryDataSource()
	counter, temp := ua.NewStringNodeID(1, "Counter"), ua.NewStringNodeID(1, "Temp")
	pds := pubsub.PublishedDataItems("M", pubsub.Var("Counter", counter, ua.TypeIDUint32), pubsub.Var("Temp", temp, ua.TypeIDDouble))
	group := pubsub.WriterGroup("G", 7, 50*time.Millisecond, pubsub.DataSetWriter("W", 3, "M"))
	var opts []pubsub.Option
	if ks != nil {
		group = pubsub.Secure(group, ua.MessageSecurityModeSignAndEncrypt, "G1")
		opts = append(opts, pubsub.WithKeySource("G1", ks))
	}
	ps, err := pubsub.New(pubsub.NewConfiguration([]*ua.PublishedDataSetDataType{pds},
		pubsub.AttachWriterGroups(pubsub.UDPConnection("UDP", url, uint16(100)), group)), append(opts, pubsub.WithDataSource(values))...)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	_ = values.Set(counter, uint32(41))
	_ = values.Set(temp, 21.5)
	return values
}

func subscribeFields(t *testing.T, c drv.Conn, items ...*pb.Item) chan *pb.Value {
	t.Helper()
	got := make(chan *pb.Value, 256)
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), items, 100, func(vs []*pb.Value) {
		for _, v := range vs {
			got <- v
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return got
}

func waitFor(t *testing.T, got chan *pb.Value, ok func(*pb.Value) bool) *pb.Value {
	t.Helper()
	for {
		select {
		case v := <-got:
			if ok(v) {
				return v
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no such value")
		}
	}
}

func TestPubSubOverUDP(t *testing.T) {
	url := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	ps := NewPubSub("")
	if _, err := ps.Dial(context.Background(), `{"address":"`+url+`","messageReceiveTimeoutMs":300}`); err == nil {
		t.Fatal("up with no publisher heard")
	}
	values := publish(t, url, nil)
	// The dial's context ends with the dial; the subscriber goes on.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c, err := ps.Dial(ctx, `{"address":"`+url+`","messageReceiveTimeoutMs":2000}`)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Up means heard: the writer heard is there to browse at once.
	n := 0
	_ = c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{}, func(*pb.BrowseNode) error { n++; return nil })
	if n == 0 {
		t.Fatal("up, and nothing heard to browse")
	}
	items := []*pb.Item{{ItemId: 1, Address: "100/7/3/#0"}, {ItemId: 2, Address: "*/*/3/#1"}, {ItemId: 3, Address: "100/7/9/#0"}}
	for _, it := range items {
		if _, err := ps.Validate(it); err != nil {
			t.Fatal(err)
		}
	}
	got := subscribeFields(t, c, items...)
	waitFor(t, got, func(v *pb.Value) bool { return v.GetItemId() == 1 && v.GetU() == 41 })
	waitFor(t, got, func(v *pb.Value) bool { return v.GetItemId() == 2 && v.GetD() == 21.5 })
	vals, _ := c.Read(context.Background(), items)
	if vals[0].GetU() != 41 || vals[1].GetD() != 21.5 || vals[2].GetQuality() == drv.QualityGood {
		t.Fatalf("read %v", vals)
	}
	var nodes []string
	_ = c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{}, func(n *pb.BrowseNode) error {
		nodes = append(nodes, n.GetAddress())
		return nil
	})
	if fmt.Sprint(nodes) != "[100/7/3 100/7/3/#0 100/7/3/#1]" {
		t.Errorf("browse %v", nodes)
	}
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: items[0]}}); st[0].GetOk() {
		t.Error("a PubSub point was written")
	}
	_ = values
}

// A publisher that falls silent fails the link (the host redials, and is not up until one is heard again).
func TestPubSubSilenceFailsTheLink(t *testing.T) {
	url := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	stop := publishFor(t, url)
	c, err := NewPubSub("").Dial(context.Background(), `{"address":"`+url+`","messageReceiveTimeoutMs":500}`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	stop()
	select {
	case err := <-c.(drv.Watcher).Failed():
		t.Logf("failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("a silent publisher left the link up")
	}
}

func publishFor(t *testing.T, url string) func() {
	t.Helper()
	pds := pubsub.PublishedDataItems("M", pubsub.Var("Counter", ua.NewStringNodeID(1, "Counter"), ua.TypeIDUint32))
	ps, err := pubsub.New(pubsub.NewConfiguration([]*ua.PublishedDataSetDataType{pds}, pubsub.AttachWriterGroups(
		pubsub.UDPConnection("UDP", url, uint16(5)), pubsub.WriterGroup("G", 1, 50*time.Millisecond, pubsub.DataSetWriter("W", 1, "M")))),
		pubsub.WithDataSource(pubsub.NewMemoryDataSource()))
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return func() { _ = ps.Close() }
}

// A secured group: the keys come from a Security Key Service (a go-opcua server) over a signed and encrypted session.
func TestPubSubWithKeysFromASecurityKeyService(t *testing.T) {
	ks := security.NewKeyService()
	if err := ks.AddSecurityGroup(security.SecurityGroupConfig{SecurityGroupID: "G1", SecurityPolicyURI: security.PolicyURIAes256CTR,
		KeyLifetime: time.Hour, MaxFutureKeyCount: 2, MaxPastKeyCount: 2}); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, append(serverIdentities(t), server.EnableSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeUserName), server.WithUsernameValidator(func(u, p string) error {
			if u == "keys" && p == "pw" {
				return nil
			}
			return ua.StatusBadUserAccessDenied
		}))...)
	if _, err := r.srv.EnableSecurityKeyService(ks); err != nil {
		t.Fatal(err)
	}
	src, err := ks.KeySource("G1")
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	cfg, _ := json.Marshal(map[string]any{"address": url, "securityMode": "SignAndEncrypt", "securityGroupId": "G1",
		"sksEndpointUrl": r.url, "sksUsername": "keys", "sksPassword": "pw"})
	publish(t, url, src)
	c, err := NewPubSub(t.TempDir()).Dial(context.Background(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got := subscribeFields(t, c, &pb.Item{ItemId: 1, Address: "100/7/3/#0"})
	waitFor(t, got, func(v *pb.Value) bool { return v.GetU() == 41 })
}

func TestPubSubAddressesAndSettingsAreChecked(t *testing.T) {
	for _, a := range []string{"100/7/3", "a/b/c/d", "100/70000/3/x", "100/7/3/#x"} {
		if _, err := (&PubSub{}).Validate(&pb.Item{Address: a}); err == nil {
			t.Errorf("%s accepted", a)
		}
	}
	for _, cfg := range []string{`{"address":"http://x"}`, `{"address":"mqtt://broker"}`, `{"address":"opc.eth://01-00-5e-00-00-01"}`,
		`{"address":"opc.udp://127.0.0.1:1","securityMode":"Sign"}`} {
		if _, err := NewPubSub("").Dial(context.Background(), cfg); err == nil {
			t.Errorf("%s accepted", cfg)
		}
	}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// An action point calls a PubSub Action of a Responder (go-opcua's, over UDP): the write is the request, the response
// is the point's value; a Bad result is the write's error.
func TestAPubSubActionIsCalled(t *testing.T) {
	for _, role := range []string{"subscriber", "requestor"} {
		t.Run(role, func(t *testing.T) { callAction(t, role) })
	}
}

// callAction: a subscriber is up once it hears a DataSet; a requestor (Actions only) once its transport is open,
// with no publisher on its address at all.
func callAction(t *testing.T, role string) {
	resp := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	mine := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	calc := pubsub.PublishedActions("Calc",
		[]pubsub.Field{{Name: "A", Type: ua.TypeIDInt32}, {Name: "B", Type: ua.TypeIDInt32}},
		[]pubsub.Field{{Name: "Sum", Type: ua.TypeIDInt32}},
		pubsub.ActionTargetOf(1, "Add"))
	responder, err := pubsub.New(pubsub.NewConfiguration([]*ua.PublishedDataSetDataType{calc},
		pubsub.AttachWriterGroups(pubsub.UDPConnection("UDP", resp, "responder-1"),
			pubsub.WriterGroup("Actions", 1, 100*time.Millisecond, pubsub.DataSetWriter("Calc", 100, "Calc")))),
		pubsub.WithActionHandler("Calc", 1, func(_ context.Context, in []*ua.Variant) ([]*ua.Variant, ua.StatusCode) {
			if in[1].Value().(int32) == 0 {
				return nil, ua.StatusBadInvalidArgument
			}
			return []*ua.Variant{ua.MustVariant(in[0].Value().(int32) + in[1].Value().(int32))}, ua.StatusGood
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := responder.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer responder.Close()
	if role == "subscriber" {
		publish(t, mine, nil)
	}
	c, err := NewPubSub("").Dial(context.Background(), `{"address":"`+mine+`","publisherId":"gateway-7","role":"`+role+`","messageReceiveTimeoutMs":1000}`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := json.Marshal(map[string]any{"requestAddress": resp, "requestFields": "A:Int32, B:Int32", "responseFields": "Sum:Int32", "resendIntervalMs": 100, "timeoutMs": 5000})
	act := &pb.Item{ItemId: 9, Address: "action:responder-1/100/1", OptionsJson: string(b)}
	if _, err := (&PubSub{}).Validate(act); err != nil {
		t.Fatal(err)
	}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: act, Value: drv.ToValue(9, map[string]any{"A": 2.0, "B": 3.0}, 0)}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("call: %v %v", err, st)
	}
	v, _ := c.Read(context.Background(), []*pb.Item{act})
	if v[0].GetJson() != `{"outputs":{"Sum":5},"status":0}` {
		t.Fatalf("response %s", v[0].GetJson())
	}
	st, _ = c.Write(context.Background(), []*pb.WriteItem{{Item: act, Value: drv.ToValue(9, []any{2.0, 0.0}, 0)}})
	if st[0].GetOk() {
		t.Fatal("a Bad result was a good write")
	}
}

func TestARequestorFailsWhenItsTransportDoes(t *testing.T) {
	if _, err := NewPubSub("").Dial(context.Background(), `{"address":"mqtt://127.0.0.1:1","role":"requestor"}`); err == nil {
		t.Fatal("a requestor was up with its broker unreachable")
	}
	if _, err := NewPubSub("").Dial(context.Background(), `{"address":"opc.udp://127.0.0.1:1","role":"publisher"}`); err == nil {
		t.Fatal("an unknown role was taken")
	}
}
