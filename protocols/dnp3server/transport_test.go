// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/secauth"
)

// pki is a throwaway CA and a certificate of it for each end, as PEM (made per run, never kept).
type pki struct{ ca, outCert, outKey, masterCert, masterKey string }

func newPKI(t *testing.T) pki {
	t.Helper()
	key := func() *ecdsa.PrivateKey { k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); return k }
	pemOf := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }
	caKey := key()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	ca, _ := x509.ParseCertificate(caDER)
	leaf := func(n int64, name string) (string, string) {
		k := key()
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name, "localhost"},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
		kder, _ := x509.MarshalECPrivateKey(k)
		return pemOf("CERTIFICATE", der), pemOf("EC PRIVATE KEY", kder)
	}
	p := pki{ca: pemOf("CERTIFICATE", caDER)}
	p.outCert, p.outKey = leaf(2, "outstation")
	p.masterCert, p.masterKey = leaf(3, "master")
	return p
}

// master is the master's TLS: its certificate, and the CA the outstation's chains to.
func (p pki) master(t *testing.T, cert, key string) *tls.Config {
	t.Helper()
	c, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(p.ca))
	return &tls.Config{Certificates: []tls.Certificate{c}, RootCAs: pool, ClientCAs: pool, ServerName: "outstation", MinVersion: tls.VersionTLS12}
}

func readsPSI(t *testing.T, c *client.Client) {
	t.Helper()
	r, err := c.Read(ctx(t), app.IndexRange(app.GV(30, 0), 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := byKey(r.Measurements())["g30/0"].(app.Analog); !ok || v.Value != 12.5 {
		t.Fatalf("analog input: %+v", r.Measurements())
	}
}

func TestTLSAsksEveryMasterForItsCertificate(t *testing.T) {
	p := newPKI(t)
	cfg := baseConfig()
	cfg.Transport, cfg.TLS = "tls", &TLS{CertPem: p.outCert, KeyPem: p.outKey, CaPem: p.ca}
	s := startServer(t, cfg, &fakeCore{})
	readsPSI(t, dialMaster(t, s, 10, client.WithTLS(p.master(t, p.masterCert, p.masterKey))))
	// A master without a certificate of the CA is refused.
	other := newPKI(t)
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tc := p.master(t, other.masterCert, other.masterKey)
	if c, err := client.Dial(cctx, fmt.Sprintf("127.0.0.1:%d", s.Port()), client.WithAddresses(1, 10), client.WithTLS(tc),
		client.WithStartup(client.Startup{Integrity: true}), client.WithResponseTimeout(time.Second)); err == nil {
		_ = c.Close()
		t.Error("a master with another CA's certificate was answered")
	}
}

func TestUDP(t *testing.T) {
	cfg := baseConfig()
	cfg.Transport = "udp"
	s := startServer(t, cfg, &fakeCore{})
	readsPSI(t, dialMaster(t, s, 10, client.WithStream(client.UDP(fmt.Sprintf("127.0.0.1:%d", s.Port())))))
}

// TestTheOutstationConnectsToItsMaster: with dialMaster set, the outstation connects out (TLS here, checking the
// master's certificate and name) and serves the master on that connection.
func TestTheOutstationConnectsToItsMaster(t *testing.T) {
	p := newPKI(t)
	ml, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	master, masterKey := p.masterCert, p.masterKey
	srvTLS := p.master(t, master, masterKey)
	srvTLS.ClientAuth = tls.RequireAndVerifyClientCert
	l := tls.NewListener(ml, srvTLS)
	cfg := baseConfig()
	cfg.Points = cfg.Points[:9] // one outstation
	cfg.Transport = "tls"
	cfg.DialMaster = fmt.Sprintf("localhost:%d", ml.Addr().(*net.TCPAddr).Port)
	cfg.TLS = &TLS{CertPem: p.outCert, KeyPem: p.outKey, CaPem: p.ca}
	s := startServer(t, cfg, &fakeCore{})
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(cctx, "outstation", client.WithAddresses(1, 10), client.WithStream(client.Accept(l)),
		client.WithStartup(client.Startup{}), client.WithResponseTimeout(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	readsPSI(t, c)
	if !strings.Contains(s.describe(), "connecting to its master at "+cfg.DialMaster) {
		t.Errorf("describe: %s", s.describe())
	}
}

// TestSecureAuthenticationChallengesCommands: a master with the update key commands (a control is critical:
// challenged, then executed); one with another key is not answered.
func TestSecureAuthenticationChallengesCommands(t *testing.T) {
	key := []byte("an AES-256 update key, 32 octets")[:32]
	core := &fakeCore{}
	cfg := baseConfig()
	cfg.SecureAuth = &SecureAuth{User: 1, UpdateKey: hex.EncodeToString(key), MAC: "hmac-sha256-16", StatisticsClass: 1}
	s := startServer(t, cfg, core)
	for _, aggressive := range []bool{false, true} {
		opts := []client.Option{client.WithSecureAuthentication(secauth.User{Number: 1, UpdateKey: key})}
		if aggressive {
			opts = append(opts, client.WithAggressiveMode())
		}
		m := dialMaster(t, s, 10, opts...)
		st, err := m.Operate(ctx(t), client.DirectOperate, client.CROB(0, app.OpLatchOn, 0, 0))
		if err != nil || st[0] != app.StatusSuccess {
			t.Fatalf("aggressive=%v: %v %v", aggressive, st, err)
		}
		if w := core.taken(); len(w) != 1 {
			t.Fatalf("aggressive=%v: writes %v", aggressive, w)
		}
		_ = m.Close()
	}
	// Another key: nothing reaches core.
	cfg.Version, cfg.SecureAuth.Aggressive = 2, false
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	wrong := []byte("another AES-256 update key, 32 o")[:32]
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, err := client.Dial(cctx, fmt.Sprintf("127.0.0.1:%d", s.Port()), client.WithAddresses(1, 10), client.WithResponseTimeout(time.Second),
		client.WithSecureAuthentication(secauth.User{Number: 1, UpdateKey: wrong})); err == nil {
		st, err := c.Operate(cctx, client.DirectOperate, client.CROB(0, app.OpLatchOn, 0, 0))
		_ = c.Close()
		if err == nil && st[0] == app.StatusSuccess {
			t.Error("a master with another update key commanded an output")
		}
	}
	if w := core.taken(); len(w) != 0 {
		t.Errorf("core saw %v", w)
	}
}

// TestSecureAuthenticationUsersWithRoles: users with a role and their own update keys beside the user without one; an
// operator commands, a viewer is refused; a change of the users is taken by the running outstation, its masters
// still connected.
func TestSecureAuthenticationUsersWithRoles(t *testing.T) {
	k1 := []byte("the user without a role's key 32")[:32]
	k2 := []byte("operator two's update key, 16 o.")[:16]
	k3 := []byte("viewer three's AES-256 key, 32 o")[:32]
	core := &fakeCore{}
	cfg := baseConfig()
	cfg.SecureAuth = &SecureAuth{User: 1, UpdateKey: hex.EncodeToString(k1), MAC: "hmac-sha256-16", StatisticsClass: 1, Users: []SAUser{
		{User: 2, Role: "operator", UpdateKey: hex.EncodeToString(k2)}, {User: 3, Role: "viewer", UpdateKey: hex.EncodeToString(k3)}}}
	s := startServer(t, cfg, core)
	operates := func(m *client.Client) bool {
		st, err := m.Operate(ctx(t), client.DirectOperate, client.CROB(0, app.OpLatchOn, 0, 0))
		return err == nil && st[0] == app.StatusSuccess
	}
	two := dialMaster(t, s, 10, client.WithSecureAuthentication(secauth.User{Number: 2, UpdateKey: k2}))
	three := dialMaster(t, s, 10, client.WithAddresses(2, 10), client.WithSecureAuthentication(secauth.User{Number: 3, UpdateKey: k3}))
	if !operates(two) {
		t.Fatal("the operator did not command the output")
	}
	if operates(three) {
		t.Fatal("the viewer commanded the output")
	}
	if w := core.taken(); len(w) != 1 {
		t.Fatalf("writes %v", w)
	}
	// User 3 becomes an operator and user 2 goes, while both masters stay connected.
	key := s.key
	// Each config is its own, as each one core serves is decoded anew.
	sa := *cfg.SecureAuth
	sa.Users = []SAUser{{User: 3, Role: "operator", UpdateKey: hex.EncodeToString(k3)}}
	cfg.Version, cfg.SecureAuth = 2, &sa
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if s.key != key {
		t.Fatal("the outstation was served anew")
	}
	// Its new credentials forgot its session keys: the master changes them again, then commands.
	if !operates(three) && !func() bool { time.Sleep(time.Second); return operates(three) }() {
		t.Fatal("user 3, now an operator, did not command the output")
	}
	if operates(two) {
		t.Fatal("user 2, removed, commanded the output")
	}
	if w := core.taken(); len(w) != 1 {
		t.Fatalf("writes %v", w)
	}
	// Users that are not valid change nothing.
	bad := sa
	bad.Users = []SAUser{{User: 1, Role: "operator", UpdateKey: hex.EncodeToString(k2)}}
	cfg.Version, cfg.SecureAuth = 3, &bad
	if err := s.SetConfig(cfg); err == nil {
		t.Fatal("a user with the number of the user without a role was taken")
	}
	if !operates(three) {
		t.Fatal("a refused change removed user 3")
	}
	// User 0: no user without a role, only the users with one.
	only := sa
	only.User, only.UpdateKey = 0, ""
	cfg.Version, cfg.SecureAuth = 4, &only
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if one, err := client.Dial(cctx, fmt.Sprintf("127.0.0.1:%d", s.Port()), client.WithAddresses(3, 10), client.WithResponseTimeout(time.Second),
		client.WithSecureAuthentication(secauth.User{Number: 1, UpdateKey: k1})); err == nil {
		ok := operates(one)
		_ = one.Close()
		if ok {
			t.Fatal("user 1 commanded the output with no user without a role")
		}
	}
	if again := dialMaster(t, s, 10, client.WithAddresses(4, 10), client.WithSecureAuthentication(secauth.User{Number: 3, UpdateKey: k3})); !operates(again) {
		t.Fatal("user 3 did not command the output")
	}
}
