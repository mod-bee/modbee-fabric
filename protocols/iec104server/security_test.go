// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/sec"
)

// stationCertificate is a controlling station's TLS certificate and key, made for the test.
func stationCertificate(t *testing.T, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TLS (IEC 62351-3): the gateway makes its certificate; a controlling station is refused and filed in rejected/ until
// an administrator trusts it (core moves it to trusted/certs), then served — the station checking the gateway's
// certificate too.
func TestTLSTrustOnApproval(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{TLS: true})
	own, err := os.ReadFile(filepath.Join(s.pki, "own", "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(own)
	station := stationCertificate(t, "SCADA North")
	tc := &tls.Config{Certificates: []tls.Certificate{station}, RootCAs: roots, ServerName: mustHostname(t), MinVersion: tls.VersionTLS12}
	try := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c, err := client.Dial(ctx, addr, client.WithTLS(tc))
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Interrogate(ctx, 1, asdu.QOIStation)
		return err
	}
	if err := try(); err == nil {
		t.Fatal("an untrusted controlling station was served")
	}
	// The library files the refusal from its observer, which may run after the client saw the handshake fail.
	var rejected []string
	for deadline := time.Now().Add(2 * time.Second); len(rejected) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		rejected, _ = filepath.Glob(filepath.Join(s.pki, "rejected", "SCADA North (*).der"))
	}
	if len(rejected) != 1 {
		t.Fatalf("the refused certificate is not filed: %v", rejected)
	}
	trusted := filepath.Join(s.pki, "trusted", "certs")
	if err := os.MkdirAll(trusted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(rejected[0], filepath.Join(trusted, filepath.Base(rejected[0]))); err != nil {
		t.Fatal(err)
	}
	if err := try(); err != nil {
		t.Fatalf("a trusted controlling station: %v", err)
	}
	// A change while no station is connected waits in the queue for the next trusted station that starts: TLS itself
	// verified its certificate, which is what lets a connection take its redundancy group's events.
	s.SetValues([]northbound.Value{val("flow", 10.0, 192)})
	s.SetValues([]northbound.Value{val("flow", 33.0, 192)})
	_, col := dial(t, addr, client.WithTLS(tc))
	col.wait(t, func(a *asdu.ASDU) bool {
		return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_ME_NC_1 && a.First().(asdu.MeasuredFloat).Value == 33
	})
	// Without a certificate of its own a station is refused (both ends authenticate).
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr, client.WithTLS(&tls.Config{RootCAs: roots, ServerName: mustHostname(t)})); err == nil {
		_, err = c.Interrogate(ctx, 1, asdu.QOIStation)
		_ = c.Close()
		if err == nil {
			t.Fatal("a station without a certificate was served")
		}
	}
}

func mustHostname(t *testing.T) string {
	h, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// IEC 62351-5: a listed controlling station associates with the gateway's identity (made at the first start) and
// works within its role — an operator commands, a viewer's command is refused as not authorised; an unlisted one is
// refused. The security statistics are reported as integrated totals (M_IT_TB_1) from the configured IOA on: the
// successful associations at 9000, the operation authorisation failures at 9015.
func TestSecureAuthentication(t *testing.T) {
	centre, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "control centre"}})
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := centre.PEM()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Secure: Secure{Enabled: true, AssociationID: 7, StatisticsIOA: 9000, Stations: []Station{
		{AIM: 1, Role: "operator", Certificate: string(certPEM)}, {AIM: 2, Role: "viewer", Certificate: string(certPEM)},
	}}}
	core := &fakeCore{}
	s, addr := start(t, core, cfg)
	gateway, err := sec.LoadIdentity(filepath.Join(s.pki, "sec", "cert.pem"), filepath.Join(s.pki, "sec", "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	statistic := func(col *collector, ioa asdu.IOA) asdu.IntegratedTotal {
		t.Helper()
		a := col.wait(t, func(a *asdu.ASDU) bool {
			return a.Type == asdu.M_IT_TB_1 && a.Cause == asdu.CauseSpontaneous && a.First().Address() == ioa
		})
		return a.First().(asdu.IntegratedTotal)
	}
	associate := func(aim uint16, col *collector) (*client.Client, error) {
		ep, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: aim, Identity: centre, Trust: gateway.Pin(), CommonAddr: 1})
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		opts := []client.Option{client.WithSecurity(ep)}
		if col != nil {
			opts = append(opts, client.WithHandler(col))
		}
		return client.Dial(ctx, addr, opts...)
	}
	ctx := context.Background()
	opCol := &collector{}
	op, err := associate(1, opCol)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := op.Interrogate(ctx, 1, asdu.QOIStation); err != nil || len(objects(all)) != 6 {
		t.Fatalf("an operator's interrogation: %d %v", len(objects(all)), err)
	}
	if err := op.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: false}); err != nil {
		t.Fatalf("an operator's command: %v", err)
	}
	if st := statistic(opCol, 9000+asdu.IOA(sec.StatSuccessfulAssociations)); st.Value < 1 {
		t.Fatalf("successful associations reported as %d", st.Value)
	}
	_ = op.Close()
	viewerCol := &collector{}
	viewer, err := associate(2, viewerCol)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if _, err := viewer.Interrogate(ctx, 1, asdu.QOIStation); err != nil {
		t.Fatalf("a viewer's interrogation: %v", err)
	}
	if err := viewer.Command(ctx, 1, asdu.SingleCommand{IOA: 6001, Value: true}); !isNegative(err, asdu.CauseNotAuthorized) {
		t.Fatalf("a viewer's command: %v", err)
	}
	if st := statistic(viewerCol, 9000+asdu.IOA(sec.StatOperationAuthorizationFailures)); st.Value != 1 {
		t.Fatalf("operation authorisation failures reported as %d", st.Value)
	}
	if got := core.taken(); len(got) != 1 {
		t.Fatalf("writes: %v", got)
	}
	if _, err := associate(3, nil); err == nil {
		t.Fatal("an unlisted controlling station associated")
	}
}
