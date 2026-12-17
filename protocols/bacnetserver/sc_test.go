// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/scws"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// pki is a throwaway site CA and the operational certificates it issues (P-256, as Annex AB.7.4 asks).
type pki struct {
	ca    *x509.Certificate
	key   *ecdsa.PrivateKey
	caPem string
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "site CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	return &pki{ca: ca, key: key, caPem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue is an operational certificate and its key, as PEM.
func (p *pki) issue(t *testing.T, name string, serial int64) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))
}

func freeTCP(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// scPlant is plant() over BACnet/SC, the gateway hosting the hub function its own node connects to.
func scPlant(t *testing.T, p *pki, port int) Config {
	cert, key := p.issue(t, "gateway", 2)
	c := plant()
	c.Datalink = datalinkSC
	c.SC = &SC{DeviceUUID: "6f1c2d3e-4a5b-4c6d-8e9f-a0b1c2d3e4f5", CertPem: cert, KeyPem: key, CaPem: p.caPem, Hub: true, HubPort: port}
	return c
}

// scClient is a go-bacnet client whose datalink is a BACnet/SC node of the hub at uri.
func scClient(t *testing.T, p *pki, uri string) *client.Client {
	t.Helper()
	cert, key := p.issue(t, "client", 3)
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	node, err := sc.NewNode(sc.NodeConfig{DeviceUUID: sc.DeviceUUID{1, 2, 3}, PrimaryHubURI: uri, TLS: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13},
		Verify: sc.VerifyOptions{Issuers: []*x509.Certificate{p.ca}}, Dialer: scws.Dialer{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := node.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	cli, err := client.New(client.WithTransport(node), client.WithTransactionOptions(3*time.Second, 1, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestServer_SecureConnect(t *testing.T) {
	p := newPKI(t)
	port := freeTCP(t)
	cfg := scPlant(t, p, port)
	f := &fakeCore{cfg: cfg, values: plantValues(), refuse: map[string]map[string]any{}}
	hs := httptest.NewServer(f)
	t.Cleanup(hs.Close)
	logs := &logBook{}
	srv := New(&northbound.Core{URL: hs.URL, Token: "tok", Name: "bacnet-server", HTTP: hs.Client()}, 0, "", "test", logs.logf)
	srv.SetValues(f.live())
	if err := srv.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	waitFor(t, "the gateway's node connected to its own hub", func() bool {
		st := srv.Status(context.Background()).SC
		return st != nil && st.Hub == "primary"
	})
	r := &rig{core: f, logs: logs, srv: srv, cli: scClient(t, p, fmt.Sprintf("wss://127.0.0.1:%d", port))}

	// Who-Is through the hub finds the device at its VMAC; the reads and a write go to that VMAC.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := r.cli.Discover(ctx, client.DiscoveryOptions{LowLimit: ptr(uint32(7001)), HighLimit: ptr(uint32(7001)), Window: 2 * time.Second})
	if err != nil || len(found) != 1 {
		t.Fatalf("who-is through the hub: %v %+v", err, found)
	}
	r.target = client.Target{Endpoint: found[0].ImmediatePeer}
	if got := r.read(t, temp, bacnet.PropertyPresentValue); !same(got, bacnet.RealValue(21.5)) {
		t.Fatalf("present value over BACnet/SC %+v", got)
	}
	if err := r.write(temp, bacnet.PropertyPresentValue, bacnet.RealValue(23), 0); err != nil {
		t.Fatal(err)
	}
	w := f.takeWrites()
	if len(w) != 1 || !strings.HasPrefix(fmt.Sprint(w[0]["client"]), "VMAC ") {
		t.Fatalf("the write reached core as %+v", w)
	}
	st := srv.Status(context.Background())
	if st.SC.HubNodes == nil || *st.SC.HubNodes != 2 || len(st.Clients) == 0 || !strings.HasPrefix(st.Clients[0].Address, "VMAC ") {
		t.Fatalf("status %+v %+v", st.SC, st.Clients)
	}

	// A node whose certificate another CA issued is refused by the hub.
	other := newPKI(t)
	cert, key := other.issue(t, "stranger", 4)
	pair, _ := tls.X509KeyPair([]byte(cert), []byte(key))
	n, err := sc.NewNode(sc.NodeConfig{DeviceUUID: sc.DeviceUUID{9}, PrimaryHubURI: fmt.Sprintf("wss://127.0.0.1:%d", port),
		TLS: &tls.Config{Certificates: []tls.Certificate{pair}}, Verify: sc.VerifyOptions{Issuers: []*x509.Certificate{other.ca}}, Dialer: scws.Dialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	short, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if n.WaitConnected(short) == nil {
		t.Fatal("a node of another CA joined the hub")
	}
}

func TestCheck_SecureConnect(t *testing.T) {
	p := newPKI(t)
	good := scPlant(t, p, 4443)
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"no settings":           func(c *Config) { c.SC = nil },
		"a BBMD":                func(c *Config) { c.BBMD.Enabled = true },
		"a bad UUID":            func(c *Config) { c.SC.DeviceUUID = "abc" },
		"no key":                func(c *Config) { c.SC.KeyPem = "" },
		"no CA":                 func(c *Config) { c.SC.CaPem = "" },
		"no hub at all":         func(c *Config) { c.SC.Hub = false },
		"a hub that is not wss": func(c *Config) { c.SC.PrimaryHub = "ws://hub:4443" },
		"a port out of range":   func(c *Config) { c.SC.HubPort = 0 },
		"an unknown datalink":   func(c *Config) { c.Datalink = "mstp" },
	} {
		c := scPlant(t, p, 4443)
		change(&c)
		if c.check() == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func ptr[T any](v T) *T { return &v }
