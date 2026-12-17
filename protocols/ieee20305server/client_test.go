// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305server

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/ieee20305"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The gateway's 2030.5 client (internal/ieee20305, on go-ieee20305's device agent) against this server: the function
// sets no independent server serves — load control and messaging — with pricing and a DER control, and a subscription
// that brings a change at once (the client polls once an hour here).
func TestGatewayClientOnTheGatewayServer(t *testing.T) {
	p := newPKI(t)
	core := &fakeCore{}
	s := New(core, slog.Default(), t.TempDir())
	cfg := Config{Version: 1, CertPem: p.certPem, KeyPem: p.keyPem, DeviceCaPem: p.caPem, Edition: "2018", Notifications: true, PrivateNotifications: true,
		Devices: []Device{{LFDI: p.lfdi.String(), Name: "inverter", PIN: 111115}},
		Programs: []Program{
			{Kind: "der", Name: "Site limit", Primacy: 1, Values: []Value{{Element: "opModMaxLimW", TagID: "max"}}},
			{Kind: "pricing", Name: "Tariff", Primacy: 1, Currency: 36, PriceMultiplier: -4, Values: []Value{{Element: "price", TagID: "price"}}},
			{Kind: "messaging", Name: "Notices", Primacy: 1, Values: []Value{{Element: "textMessage", TagID: "text"}}},
			{Kind: "drlc", Name: "Load", Primacy: 1, Values: []Value{{Element: "dutyCycle/normalValue", TagID: "duty"}}},
		}}
	s.SetValues([]northbound.Value{{ID: "max", V: 80.0, Q: 192}, {ID: "price", V: 2500.0, Q: 192}, {ID: "text", V: "Storm tonight", Q: 192}, {ID: "duty", V: 50.0, Q: 192}})
	if err := s.Start("127.0.0.1:0", cfg); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	// The client's notification listener: a server certificate of the devices' authority, for 127.0.0.1.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	notifyCert, notifyKey := p.certPem, p.keyPem
	key, _ := x509.MarshalPKCS8PrivateKey(p.device.PrivateKey)
	conf, _ := json.Marshal(map[string]any{
		"url": "https://" + s.Addr() + "/dcap", "certPem": pemOf("CERTIFICATE", p.device.Leaf.Raw), "keyPem": pemOf("PRIVATE KEY", key), "caPem": p.caPem,
		"pin": 111115, "pollSeconds": 3600, "notifications": "subscribe", "notifyPort": port, "notifyUrl": fmt.Sprintf("https://127.0.0.1:%d/notify", port),
		"notifyCertPem": notifyCert, "notifyKeyPem": notifyKey, "timeoutMs": 5000,
	})
	c, err := ieee20305.New().Dial(context.Background(), string(conf))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	read := func(address string, w pb.WireType) any {
		vs, err := c.Read(context.Background(), []*pb.Item{{ItemId: 1, Address: address, WireType: w}})
		if err != nil || vs[0].GetQuality() != drv.QualityGood {
			return nil
		}
		v, _ := drv.FromValue(vs[0])
		return v
	}
	want := map[string]any{"der/opModMaxLimW": 80.0, "pricing/price": 2500.0, "message/text": "Storm tonight", "drlc/active": true, "message/active": true, "pricing/active": true}
	wire := map[string]pb.WireType{"message/text": pb.WireType_STRING, "drlc/active": pb.WireType_BOOL, "message/active": pb.WireType_BOOL, "pricing/active": pb.WireType_BOOL}
	wt := func(a string) pb.WireType {
		if w, ok := wire[a]; ok {
			return w
		}
		return pb.WireType_FLOAT64
	}
	eventually(t, "every function set read", func() bool {
		for a, v := range want {
			if got := read(a, wt(a)); fmt.Sprint(got) != fmt.Sprint(v) {
				t.Logf("%s: %v", a, got)
				return false
			}
		}
		return true
	})
	if d := fmt.Sprint(read("drlc/dutyCycle", pb.WireType_JSON)); d != `{"normalValue":50}` {
		t.Fatalf("drlc/dutyCycle: %v", d)
	}

	// A change reaches the client by its subscription, long before its next poll.
	start := time.Now()
	s.SetValues([]northbound.Value{{ID: "text", V: "All clear", Q: 192}})
	eventually(t, "the changed message, notified", func() bool { return read("message/text", pb.WireType_STRING) == "All clear" })
	t.Logf("notified within %v", time.Since(start))
}
