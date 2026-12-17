// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/apdu"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/npdu"
	"github.com/otfabric/go-bacnet/server"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// go-bacnet's server does not serve LifeSafetyOperation, AuditLogQuery or audit notifications. These tests put a
// transport in front of it that answers those requests itself, from the library's own encoders and decoders, and
// passes every other datagram to the server.

// answering is a transport that answers some confirmed requests itself.
type answering struct {
	bip.Transport
	answer func(req *apdu.ConfirmedRequest) (apdu.PDU, bool)
	// seen takes every other request (a network message, an unconfirmed request) and says whether the server should
	// not get it.
	seen func(n npdu.NPDU, p apdu.PDU, from bip.Endpoint) bool
	mu   sync.Mutex
	peer bip.Endpoint // the last client heard
}

func (a *answering) Recv(ctx context.Context) (bip.InboundPacket, error) {
	for {
		pkt, err := a.Transport.Recv(ctx)
		if err != nil {
			return pkt, err
		}
		a.mu.Lock()
		a.peer = pkt.ImmediatePeer
		a.mu.Unlock()
		msg, err := bvlc.Parse(pkt.Data, gobacnet.DefaultDecodeLimits())
		if err != nil || msg.Function != bvlc.FunctionOriginalUnicastNPDU {
			return pkt, nil
		}
		n, _, err := npdu.Parse(msg.Payload, gobacnet.DefaultDecodeLimits())
		if err != nil {
			return pkt, nil
		}
		var p apdu.PDU
		if !n.NetworkMessage {
			if p, err = apdu.Parse(n.APDU, gobacnet.DefaultDecodeLimits()); err != nil {
				return pkt, nil
			}
		}
		if p.ConfirmedRequest == nil {
			if a.seen != nil && a.seen(n, p, pkt.ImmediatePeer) {
				continue
			}
			return pkt, nil
		}
		reply, ok := a.answer(p.ConfirmedRequest)
		if !ok {
			return pkt, nil
		}
		var body []byte
		switch {
		case reply.SimpleACK != nil:
			body = apdu.AppendSimpleACK(nil, *reply.SimpleACK)
		case reply.ComplexACK != nil:
			body = apdu.AppendComplexACK(nil, *reply.ComplexACK)
		}
		a.unicast(ctx, pkt.ImmediatePeer, body)
	}
}

func (a *answering) unicast(ctx context.Context, to bip.Endpoint, apduBytes []byte) {
	a.send(ctx, to, npdu.NPDU{Version: 1, APDU: apduBytes})
}

func (a *answering) send(ctx context.Context, to bip.Endpoint, n npdu.NPDU) {
	nb, _ := npdu.Append(nil, n)
	frame, _ := bvlc.Append(nil, bvlc.Message{Function: bvlc.FunctionOriginalUnicastNPDU, Payload: nb})
	_ = a.Transport.Send(ctx, bip.OutboundPacket{Data: frame, Destination: to})
}

// frontRig is go-bacnet's server behind an answering transport.
func frontRig(t *testing.T, front *answering) *rig {
	t.Helper()
	port := freePort(t)
	tr, err := bip.ListenUDP(bip.UDPConfig{LocalAddr: fmt.Sprintf("127.0.0.1:%d", port)})
	if err != nil {
		t.Fatal(err)
	}
	front.Transport = tr
	dev := must(object.NewDevice(object.DeviceConfig{Instance: 1234, Name: "dev-1234"}))
	srv := must(server.New(dev, server.WithTransport(front)))
	t.Cleanup(func() { _ = srv.Close() })
	return &rig{srv: srv, port: port}
}

// Commissioning: a device without an identity asks for one (Who-Am-I); @who-am-i lists it, and @you-are gives it its
// instance and address, sent where its Who-Am-I came from.
func TestCommissioningWhoAmIAndYouAre(t *testing.T) {
	youAre := make(chan service.YouAre, 2)
	front := &answering{answer: func(*apdu.ConfirmedRequest) (apdu.PDU, bool) { return apdu.PDU{}, false }}
	front.seen = func(_ npdu.NPDU, p apdu.PDU, _ bip.Endpoint) bool {
		if u := p.UnconfirmedRequest; u != nil && u.ServiceChoice == apdu.ServiceYouAre {
			y, err := service.DecodeYouAre(u.Payload, gobacnet.DefaultDecodeLimits())
			if err == nil {
				youAre <- y
			}
			return true
		}
		return false
	}
	r := frontRig(t, front)
	c := r.dial(t, "")
	ask := pt("device,1234/@who-am-i", pb.WireType_JSON)
	if got := read(t, c, ask).([]any); len(got) != 0 {
		t.Fatalf("before any Who-Am-I: %v", got)
	}
	var mu sync.Mutex
	var lists []any
	stop, err := c.Subscribe(ctxT(t), []*pb.Item{ask}, 60000, func(vs []*pb.Value) {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			x, _ := drv.FromValue(v)
			lists = append(lists, x)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	payload, _ := service.EncodeWhoAmI(service.WhoAmI{VendorID: 999, ModelName: "VAV-2", SerialNumber: "SN-0042"})
	front.unicast(context.Background(), front.client(), apdu.AppendUnconfirmedRequest(nil, apdu.UnconfirmedRequest{ServiceChoice: apdu.ServiceWhoAmI, Payload: payload}))
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(lists)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the Who-Am-I never reached the subscribed @who-am-i")
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := jsonText(t, read(t, c, ask))
	if !strings.Contains(got, `"model":"VAV-2"`) || !strings.Contains(got, `"serial":"SN-0042"`) || !strings.Contains(got, `"vendorId":999`) {
		t.Fatalf("@who-am-i %s", got)
	}
	var give map[string]any
	_ = json.Unmarshal([]byte(`{"vendorId":999,"model":"VAV-2","serial":"SN-0042","device":2042,"mac":"10.0.0.42:47808"}`), &give)
	if st := writeValue(t, c, pt("device,1234/@you-are", pb.WireType_JSON), give); !st.Ok {
		t.Fatalf("@you-are: %s", st.Error)
	}
	select {
	case y := <-youAre:
		if y.Device.Instance != 2042 || y.SerialNumber != "SN-0042" || len(y.MAC) != 6 || y.MAC[3] != 42 {
			t.Fatalf("You-Are %+v", y)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the device never got its You-Are")
	}
	if st := writeValue(t, c, pt("device,1234/@you-are", pb.WireType_JSON), map[string]any{"vendorId": 999.0, "model": "VAV-2", "serial": "SN-0042"}); st.Ok {
		t.Fatal("a You-Are with neither an instance nor an address was sent")
	}
}

// @routers: the routers that answer Who-Is-Router-To-Network, each with the networks it serves.
func TestRouters(t *testing.T) {
	front := &answering{answer: func(*apdu.ConfirmedRequest) (apdu.PDU, bool) { return apdu.PDU{}, false }}
	front.seen = func(n npdu.NPDU, _ apdu.PDU, from bip.Endpoint) bool {
		if !n.NetworkMessage || n.NetMsgType != npdu.NetMsgWhoIsRouterToNetwork {
			return false
		}
		front.send(context.Background(), from, npdu.NPDU{Version: 1, NetworkMessage: true, NetMsgType: npdu.NetMsgIAmRouterToNetwork, NetMsgData: []byte{0, 2, 0, 5}})
		return true
	}
	r := frontRig(t, front)
	c := r.dial(t, "")
	// The broadcast may reach other routers on this machine's networks too.
	got := jsonText(t, read(t, c, pt("device,1234/@routers", pb.WireType_JSON)))
	if want := fmt.Sprintf(`{"networks":[2,5],"router":"127.0.0.1:%d"}`, r.port); !strings.Contains(got, want) {
		t.Fatalf("@routers %s (want %s)", got, want)
	}
}

func (a *answering) client() bip.Endpoint {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.peer
}

func TestLifeSafetyAuditLogAndAuditNotifications(t *testing.T) {
	var mu sync.Mutex
	var ops []service.LifeSafetyOperationRequest
	auditLog := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeAuditLog, Instance: 1}
	when := service.DateTime{Date: gobacnet.Date{Year: 126, Month: 11, Day: 19, Weekday: 4}, Time: gobacnet.Time{Hour: 9}}
	dev1234 := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: 1234}
	answer := func(req *apdu.ConfirmedRequest) (apdu.PDU, bool) {
		switch req.ServiceChoice {
		case apdu.ServiceLifeSafetyOperation:
			op, err := service.DecodeLifeSafetyOperation(req.Payload, gobacnet.DefaultDecodeLimits())
			if err != nil {
				return apdu.PDU{}, false
			}
			mu.Lock()
			ops = append(ops, op)
			mu.Unlock()
			return apdu.PDU{SimpleACK: &apdu.SimpleACK{InvokeID: req.InvokeID, ServiceChoice: req.ServiceChoice}}, true
		case apdu.ServiceReadProperty:
			rp, err := service.DecodeReadProperty(req.Payload, gobacnet.DefaultDecodeLimits())
			if err != nil || rp.Object != auditLog {
				return apdu.PDU{}, false
			}
			body, _ := service.EncodeReadPropertyACK(service.ReadPropertyACK{Object: rp.Object, Property: rp.Property, Value: gobacnet.UnsignedValue(7)})
			return apdu.PDU{ComplexACK: &apdu.ComplexACK{InvokeID: req.InvokeID, ServiceChoice: req.ServiceChoice, Payload: body}}, true
		case apdu.ServiceAuditLogQuery:
			prop := gobacnet.PropertyReference{Identifier: gobacnet.PropertyPresentValue}
			obj := gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeAnalogValue, Instance: 1}
			body, err := service.EncodeAuditLogQueryACK(service.AuditLogQueryACK{AuditLog: auditLog, NoMoreItems: true, Records: []service.AuditLogRecordResult{
				{SequenceNumber: 6, Timestamp: when, Notification: &service.AuditNotification{Operation: 1, SourceDevice: service.AuditRecipient{Device: &dev1234},
					TargetDevice: service.AuditRecipient{Device: &dev1234}, TargetObject: &obj, TargetProperty: &prop}},
				{SequenceNumber: 7, Timestamp: when, Notification: &service.AuditNotification{Operation: 2, SourceDevice: service.AuditRecipient{Device: &dev1234},
					TargetDevice: service.AuditRecipient{Device: &dev1234}, TargetObject: &obj}},
			}})
			if err != nil {
				t.Errorf("encoding the audit log query answer: %v", err)
				return apdu.PDU{}, false
			}
			return apdu.PDU{ComplexACK: &apdu.ComplexACK{InvokeID: req.InvokeID, ServiceChoice: req.ServiceChoice, Payload: body}}, true
		}
		return apdu.PDU{}, false
	}
	front := &answering{answer: answer}
	r := frontRig(t, front)
	c := r.dial(t, "")

	if st := writeValue(t, c, pt("life-safety-zone,3/@operation", pb.WireType_STRING), "silence-audible"); !st.Ok {
		t.Fatalf("life safety operation: %s", st.Error)
	}
	if st := writeValue(t, c, pt("device,1234/@operation", pb.WireType_STRING), "reset"); !st.Ok {
		t.Fatalf("life safety operation on the device: %s", st.Error)
	}
	mu.Lock()
	if len(ops) != 2 || ops[0].Request != 2 || ops[0].Object == nil || ops[0].Object.Instance != 3 || ops[0].RequestingSource != gatewaySource ||
		ops[1].Request != 4 || ops[1].Object != nil {
		t.Fatalf("the operations the device got: %+v", ops)
	}
	mu.Unlock()

	logs := pt("audit-log,1/log-buffer", pb.WireType_JSON)
	logs.Count = 2
	got := jsonText(t, read(t, c, logs))
	if !strings.Contains(got, `"sequence":6`) || !strings.Contains(got, `"targetObject":"analog-value,1"`) || !strings.Contains(got, `"targetProperty":"present-value"`) {
		t.Fatalf("audit records %s", got)
	}

	// An audit notification the device sends the gateway reaches @audit.
	note := service.AuditNotification{Operation: 3, SourceDevice: service.AuditRecipient{Device: &dev1234}, TargetDevice: service.AuditRecipient{Device: &dev1234}}
	payload, err := service.EncodeAuditNotificationRequest([]service.AuditNotification{note})
	if err != nil {
		t.Fatal(err)
	}
	front.unicast(context.Background(), front.client(), apdu.AppendUnconfirmedRequest(nil, apdu.UnconfirmedRequest{ServiceChoice: apdu.ServiceUnconfirmedAuditNotification, Payload: payload}))
	audit := pt("device,1234/@audit", pb.WireType_JSON)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if v := read(t, c, audit); v != nil {
			if m := v.(map[string]any); m["operation"] != 3.0 || m["targetDevice"] != "device,1234" {
				t.Fatalf("audit notification %v", m)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the audit notification never reached @audit")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A BBMD's tables: a foreign device registered with it is listed and removed; a distribution table the BBMD will not
// take is refused for the point, not the link.
func TestBBMDTables(t *testing.T) {
	r := startRig(t)
	bbmdAt := bip.NewEndpoint(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(r.port)))
	fd, err := client.New(client.WithLocalAddr("127.0.0.1:0"), client.WithForeignDevice(client.ForeignDeviceConfig{BBMD: bbmdAt, TTL: 60 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fd.Close() }()
	if err := fd.WaitForeignDeviceRegistered(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	c := r.dial(t, `,"networkManagement":true`)
	fdt := pt("device,1234/@fdt", pb.WireType_JSON)
	entries := read(t, c, fdt).([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["address"] != fd.LocalEndpoint().Addr.String() {
		t.Fatalf("foreign devices %v (want %s)", entries, fd.LocalEndpoint())
	}
	if st := writeValue(t, c, fdt, fd.LocalEndpoint().Addr.String()); !st.Ok {
		t.Fatalf("removing the foreign device: %s", st.Error)
	}
	if got := read(t, c, fdt).([]any); len(got) != 0 {
		t.Fatalf("after the removal %v", got)
	}
	var table []any
	_ = json.Unmarshal([]byte(`[{"address":"127.0.0.1:47808","mask":"255.255.255.255"}]`), &table)
	st := writeValue(t, c, pt("device,1234/@bdt", pb.WireType_JSON), table)
	if st.Ok || !strings.Contains(st.Error, "BVLC") {
		t.Fatalf("the BBMD NAKs a Write-BDT (as bacnet-stack does): %+v", st)
	}
	// Without the connection's BBMD table changes, nothing is sent.
	plain := r.dial(t, "")
	if st := writeValue(t, plain, fdt, "127.0.0.1:1"); st.Ok {
		t.Fatal("a foreign device was removed with BBMD table changes off")
	}
}
