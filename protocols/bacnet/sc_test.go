// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/scws"
	"github.com/otfabric/go-bacnet/server"
	"github.com/otfabric/go-bacnet/server/object"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type scPKI struct {
	ca  *x509.Certificate
	key *ecdsa.PrivateKey
}

func (p *scPKI) issue(t *testing.T, name string, serial int64) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))
}

func newSCPKI(t *testing.T) (*scPKI, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "site CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	ca, _ := x509.ParseCertificate(der)
	return &scPKI{ca: ca, key: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func pairOf(t *testing.T, certPem, keyPem string) tls.Certificate {
	t.Helper()
	p, err := tls.X509KeyPair([]byte(certPem), []byte(keyPem))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A connection over BACnet/SC: the gateway a node of the site's hub, the device (a node of the same hub) found by
// its instance and read through it; a hub that refuses the gateway's certificate is no connection.
func TestDial_SecureConnect(t *testing.T) {
	p, caPem := newSCPKI(t)
	verify := sc.VerifyOptions{Issuers: []*x509.Certificate{p.ca}}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	hc, hk := p.issue(t, "hub", 2)
	hub, err := sc.NewHub(sc.HubConfig{DeviceUUID: sc.DeviceUUID{1}, TLS: &tls.Config{Certificates: []tls.Certificate{pairOf(t, hc, hk)}}, Verify: verify,
		Listener: scws.Listener{Address: addr}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	uri := "wss://" + addr

	dc, dk := p.issue(t, "device", 3)
	node, err := sc.NewNode(sc.NodeConfig{DeviceUUID: sc.DeviceUUID{2}, PrimaryHubURI: uri, TLS: &tls.Config{Certificates: []tls.Certificate{pairOf(t, dc, dk)}},
		Verify: verify, Dialer: scws.Dialer{}})
	if err != nil {
		t.Fatal(err)
	}
	dev := must(object.NewDevice(object.DeviceConfig{Instance: 4321, Name: "sc-device"}))
	if err := dev.Add(must(object.NewAnalogValue(object.PointConfig{Instance: 1, Name: "AV1", Units: 62, Value: 21.5}))); err != nil {
		t.Fatal(err)
	}
	srv := must(server.New(dev, server.WithTransport(node)))
	t.Cleanup(func() { _ = srv.Close() })

	gc, gk := p.issue(t, "gateway", 4)
	cfg := func(cert, key, ca string) string {
		b, _ := json.Marshal(map[string]any{"datalink": "sc", "deviceInstance": 4321, "timeoutMs": 2000, "scPrimaryHub": uri, "scCertPem": cert, "scKeyPem": key, "scCaPem": ca})
		return string(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := node.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	dc2, err := New().Dial(ctx, cfg(gc, gk, caPem))
	if err != nil {
		t.Fatal(err)
	}
	c := dc2.(*conn)
	defer c.Close()
	if v := read(t, c, pt("analog-value,1/present-value", pb.WireType_FLOAT32)); fmt.Sprint(v) != "21.5" {
		t.Fatalf("present value over BACnet/SC: %v", v)
	}

	// Find devices through the hub: the device, as a connection over the same hub.
	disc, _ := json.Marshal(map[string]any{"datalink": "sc", "scPrimaryHub": uri, "scCertPem": gc, "scKeyPem": gk, "scCaPem": caPem})
	var got []*pb.DiscoveredDevice
	if err := New().Discover(ctx, &pb.DiscoverRequest{ConfigJson: string(disc)}, func(d *pb.DiscoveredDevice) error { got = append(got, d); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0].ConfigJson, `"deviceInstance":4321`) || !strings.Contains(got[0].ConfigJson, `"datalink":"sc"`) || got[0].Name == "" {
		t.Fatalf("discovered %+v", got)
	}

	// A certificate another CA issued: the hub refuses the node, and the connection is not made.
	other, otherCA := newSCPKI(t)
	oc, ok := other.issue(t, "stranger", 5)
	short, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if _, err := New().Dial(short, cfg(oc, ok, otherCA)); err == nil {
		t.Fatal("a gateway certificate of another CA was taken")
	}
	for _, bad := range []string{
		`{"datalink":"sc","scPrimaryHub":"` + uri + `"}`,
		`{"datalink":"sc","deviceInstance":1,"scPrimaryHub":"ws://hub"}`,
		`{"datalink":"mstp","deviceInstance":1}`,
	} {
		if _, err := New().Dial(short, bad); err == nil || strings.Contains(err.Error(), "panic") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
