// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
)

var roleOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 50316, 802, 1}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Site CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{cert: c, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// client is a client certificate of the CA with a Modbus Role ("" for none).
func (ca *testCA) client(t *testing.T, role string) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "SCADA " + role},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if role != "" {
		v, _ := asn1.MarshalWithParams(role, "utf8")
		tmpl.ExtraExtensions = []pkix.Extension{{Id: roleOID, Value: v}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// MBAPS: a client of the uploaded CA is served by its role (read-write, read-only), any other role is refused and
// counted, a client of another CA is not let in.
func TestTLSClientsAreServedByTheirRole(t *testing.T) {
	ca := newTestCA(t)
	pki := t.TempDir()
	if err := os.WriteFile(filepath.Join(pki, "clients-ca.pem"), ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	core := &fakeCore{}
	s := New(core, t.Logf)
	if err := s.SetConfig(Config{Version: 1, UnitIDs: []int{1}, Points: testMap}); err != nil {
		t.Fatal(err)
	}
	s.SetValues(map[string]Value{"speed": {-1200, 192}})
	lim := DefaultLimits
	lim.Security = Security{TLS: true, PKI: pki, ReadWrite: []string{"operator"}, ReadOnly: []string{"viewer"}}
	addr, err := s.Start("127.0.0.1:0", lim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	own, err := os.ReadFile(filepath.Join(pki, "own", "cert.pem"))
	if err != nil {
		t.Fatalf("the server made its certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(own)
	dial := func(cert tls.Certificate) *gomodbus.Client {
		c, err := gomodbus.New(gomodbus.Config{URL: "tcp+tls://" + addr.String(), TLSClientCert: &cert, TLSRootCAs: roots, Timeout: 3 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Open(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	ctx := context.Background()

	op := dial(ca.client(t, "operator"))
	if v, err := op.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err != nil || len(v) != 1 || int16(v[0]) != -1200 {
		t.Fatalf("a read-write role reads: %v %v", v, err)
	}
	if err := op.WriteRegister(ctx, 1, 0, 7); err != nil {
		t.Fatalf("a read-write role writes: %v", err)
	}
	if w := core.taken(); len(w) != 1 {
		t.Fatalf("the write reached core: %v", w)
	}

	ro := dial(ca.client(t, "viewer"))
	if _, err := ro.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err != nil {
		t.Fatalf("a read-only role reads: %v", err)
	}
	if err := ro.WriteRegister(ctx, 1, 0, 8); err == nil {
		t.Fatal("a read-only role wrote")
	}
	other := dial(ca.client(t, "contractor"))
	if _, err := other.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err == nil {
		t.Fatal("a role that is neither read")
	}
	none := dial(ca.client(t, ""))
	if _, err := none.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err == nil {
		t.Fatal("a certificate without a role read")
	}
	if w := core.taken(); len(w) != 1 {
		t.Fatalf("no refused write reached core: %v", w)
	}
	if st := s.Status(); st.Refused < 3 || st.LastError == nil {
		t.Fatalf("the refusals are counted and shown: %+v", st)
	}

	// A client of another CA is not let in.
	stranger := newTestCA(t)
	cert := stranger.client(t, "operator")
	c, err := gomodbus.New(gomodbus.Config{URL: "tcp+tls://" + addr.String(), TLSClientCert: &cert, TLSRootCAs: roots, Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Open(); err == nil {
		if _, err := c.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err == nil {
			t.Fatal("a client of another CA was served")
		}
	}
}
