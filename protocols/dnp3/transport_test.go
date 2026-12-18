// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/link"
	"github.com/otfabric/go-dnp3/secauth"
	"github.com/otfabric/go-dnp3/server"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// pki is a CA and a certificate of it for each end, as PEM.
type pki struct{ ca, outCert, outKey, gwCert, gwKey string }

func newPKI(t *testing.T) pki {
	t.Helper()
	key := func() *ecdsa.PrivateKey { k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); return k }
	pemOf := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }
	caKey := key()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "rig CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	ca, _ := x509.ParseCertificate(caDER)
	leaf := func(n int64, name string) (string, string) {
		k := key()
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
		kder, _ := x509.MarshalECPrivateKey(k)
		return pemOf("CERTIFICATE", der), pemOf("EC PRIVATE KEY", kder)
	}
	p := pki{ca: pemOf("CERTIFICATE", caDER)}
	p.outCert, p.outKey = leaf(2, "outstation")
	p.gwCert, p.gwKey = leaf(3, "gateway")
	return p
}

func (p pki) server(t *testing.T) *tls.Config {
	cert, err := tls.X509KeyPair([]byte(p.outCert), []byte(p.outKey))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(p.ca))
	return &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: pool, RootCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
		MinVersion: tls.VersionTLS12, ServerName: "gateway"}
}

func (p pki) config(extra map[string]any) string {
	m := map[string]any{"tls": true, "caPem": p.ca, "certPem": p.gwCert, "keyPem": p.gwKey, "timeoutMs": 3000}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func outstation(t *testing.T, opts ...server.Option) *server.Server {
	t.Helper()
	cmds := &commands{}
	out, err := server.New(append([]server.Option{server.WithAddress(link.Address(10)), server.WithMasters(link.Address(1)),
		server.WithHandler(cmds)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	cmds.s = out
	_ = out.Database().AddAnalogInput(0, server.PointConfig{Class: 1, StaticVariation: 5}, app.Analog{Value: 11.05, Flags: app.FlagOnline})
	_ = out.Database().AddBinaryOutput(0, server.PointConfig{Class: 1}, app.Binary{Flags: app.FlagOnline})
	t.Cleanup(func() { _ = out.Close() })
	return out
}

func readsAI(t *testing.T, c *conn) {
	t.Helper()
	if v, q := read(t, c, item(1, "ai:0", pb.WireType_FLOAT32)); q != 192 || v.(float64) < 11 || v.(float64) > 11.1 {
		t.Fatalf("AI 0 over %s: %v quality %d", c.where, v, q)
	}
}

func TestTLS(t *testing.T) {
	p := newPKI(t)
	out := outstation(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = out.Serve(tls.NewListener(l, p.server(t))) }()
	c := dial(t, p.config(map[string]any{"host": "127.0.0.1", "port": l.Addr().(*net.TCPAddr).Port, "serverName": "outstation"}))
	readsAI(t, c)
	// A certificate of another CA is refused.
	other := newPKI(t)
	if _, err := New().Dial(context.Background(), other.config(map[string]any{"host": "127.0.0.1", "port": l.Addr().(*net.TCPAddr).Port, "serverName": "outstation"})); err == nil {
		t.Error("a gateway with a certificate of another CA connected")
	}
}

func TestUDP(t *testing.T) {
	out := outstation(t)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = out.ServeUDP(pc) }()
	c := dial(t, fmt.Sprintf(`{"transport":"udp","host":"127.0.0.1","port":%d,"timeoutMs":3000}`, pc.LocalAddr().(*net.UDPAddr).Port))
	readsAI(t, c)
	write(t, c, item(2, "bo:0", pb.WireType_BOOL), on)
}

// The outstation connects to the gateway: plain, and with TLS (the gateway is then the TLS server).
func TestTheOutstationConnects(t *testing.T) {
	for _, secure := range []bool{false, true} {
		port := freePort(t)
		var opts []server.Option
		cfg := fmt.Sprintf(`{"transport":"listen","listenPort":%d,"host":"127.0.0.1","timeoutMs":3000}`, port)
		if secure {
			p := newPKI(t)
			opts = append(opts, server.WithTLS(p.server(t)))
			cfg = p.config(map[string]any{"transport": "listen", "listenPort": port, "host": "127.0.0.1"})
		}
		out := outstation(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_ = out.DialAndServe(ctx, fmt.Sprintf("127.0.0.1:%d", port), server.Redial{MinDelay: 50 * time.Millisecond, MaxDelay: 200 * time.Millisecond})
		}()
		c := dial(t, cfg)
		readsAI(t, c)
		cancel()
	}
}

// A dual end point dials the outstation and listens for it too.
func TestDualEndpoint(t *testing.T) {
	out := outstation(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = out.Serve(l) }()
	c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"listenPort":%d,"timeoutMs":3000}`, l.Addr().(*net.TCPAddr).Port, freePort(t)))
	readsAI(t, c)
}

func TestSecureAuthentication(t *testing.T) {
	key := []byte("an AES-256 update key, 32 octets")[:32]
	out := outstation(t, server.WithSecureAuthentication(server.SecureAuth{User: secauth.User{Number: 1, UpdateKey: key}}))
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = out.Serve(l) }()
	port := l.Addr().(*net.TCPAddr).Port
	for _, aggressive := range []bool{false, true} {
		c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"saUpdateKey":%q,"saAggressive":%v}`, port, hex.EncodeToString(key), aggressive))
		write(t, c, item(1, "bo:0", pb.WireType_BOOL), on) // a control is critical: challenged, and answered
		write(t, c, item(1, "bo:0", pb.WireType_BOOL), off)
		if v, _ := read(t, c, item(2, "master-statistic:0", pb.WireType_UINT32)); v == nil {
			t.Error("no security statistic of the gateway")
		}
		_ = c.Close()
	}
	wrong := strings.Repeat("ab", 32)
	if _, err := New().Dial(context.Background(), fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":2000,"saUpdateKey":%q}`, port, wrong)); err == nil {
		t.Error("a gateway with the wrong update key connected")
	}
	if _, err := New().Dial(context.Background(), `{"host":"127.0.0.1","saUpdateKey":"abc"}`); err == nil || !strings.Contains(err.Error(), "hexadecimal") {
		t.Errorf("a short update key: %v", err)
	}
}

// A second dial of the same settings (Browse, Test) shares the live association: the outstation keeps one per
// master address. The connection closes with its last user.
func TestOneAssociationPerOutstation(t *testing.T) {
	out := outstation(t, server.WithMaxConnections(1))
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = out.Serve(l) }()
	cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000}`, l.Addr().(*net.TCPAddr).Port)
	first := dial(t, cfg)
	second, err := New().Dial(context.Background(), cfg)
	if err != nil {
		t.Fatalf("a second dial: %v", err)
	}
	if b, ok := second.(borrowed); !ok || b.conn != first {
		t.Fatalf("the second dial is not the first connection: %T", second)
	}
	_ = second.Close()
	readsAI(t, first) // still open
	_ = first.Close()
	if first.m.State() == dnp3.StateConnected {
		t.Error("the last Close left the connection open")
	}
	// the outstation frees its one place when it sees the first connection close; a dial before that is refused
	var third *conn
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := New().Dial(context.Background(), cfg)
		if err == nil {
			third = c.(*conn)
			t.Cleanup(func() { _ = c.Close() })
			break
		}
		if out.LimitStats().ConnectionsRefused == 0 || time.Now().After(deadline) {
			t.Fatalf("a dial after the last Close: %v", err)
		}
	}
	if third == first {
		t.Error("a dial after the last Close reused the closed connection")
	}
	readsAI(t, third)
}

// Over UDP nothing closes when the outstation goes: polls that go unanswered fail the connection.
func TestASilentOutstationFails(t *testing.T) {
	out := outstation(t)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = out.ServeUDP(pc) }()
	c := dial(t, fmt.Sprintf(`{"transport":"udp","host":"127.0.0.1","port":%d,"timeoutMs":500,"eventScanMs":200}`, pc.LocalAddr().(*net.UDPAddr).Port))
	readsAI(t, c)
	_ = out.Close()
	_ = pc.Close()
	select {
	case err := <-c.Failed():
		if !strings.Contains(err.Error(), "stopped answering") {
			t.Errorf("failed with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a silent outstation left the connection up")
	}
}
