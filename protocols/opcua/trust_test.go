// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

func selfSigned(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// A server's certificate is trusted on first use: kept, accepted again, and a different one is refused with both
// fingerprints and the file to remove. These are P-256 certificates, kept apart from the server's RSA one.
func TestAServerCertificateIsTrustedOnFirstUse(t *testing.T) {
	p := New(t.TempDir())
	const url = "opc.tcp://plc-7:4840/UA/Server"
	first, other := selfSigned(t, "first"), selfSigned(t, "other")
	if c, err := p.trust(url, first); err != nil || c.Subject.CommonName != "first" {
		t.Fatalf("first use: %v, %v", c, err)
	}
	if b, err := os.ReadFile(p.trustFile(url + "\x00nistP256")); err != nil || string(b) != string(first) {
		t.Fatalf("the first certificate was not kept at %s: %v", p.trustFile(url+"\x00nistP256"), err)
	}
	if _, err := p.trust(url, first); err != nil {
		t.Fatalf("the same certificate again: %v", err)
	}
	_, err := p.trust(url, other)
	if err == nil || !strings.Contains(err.Error(), fingerprint(other)) || !strings.Contains(err.Error(), fingerprint(first)) ||
		!strings.Contains(err.Error(), p.trustFile(url+"\x00nistP256")) || !strings.HasPrefix(err.Error(), "the server at "+url+" presents") {
		t.Fatalf("a different certificate: %v", err)
	}
	// Another endpoint on the same host is its own.
	if _, err := p.trust("opc.tcp://plc-7:4841/UA/Server", other); err != nil {
		t.Fatalf("another endpoint: %v", err)
	}
	// Removing the file trusts the next certificate.
	if err := os.Remove(p.trustFile(url + "\x00nistP256")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.trust(url, other); err != nil {
		t.Fatalf("after removing the trusted one: %v", err)
	}
}

// A certificate a GDS issued goes with the CAs of the GDS's trust list when one of them signed it; one none of them
// signed (a self-signed certificate) goes alone.
func TestAGDSIssuedCertificateIsSentWithItsIssuers(t *testing.T) {
	ca, caKey := testCA(t, "GDS CA")
	other, _ := testCA(t, "Another CA")
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "gateway"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	got := issuersOf(leafDER, []*x509.Certificate{ca, other})
	if len(got) != 2 || !bytes.Equal(got[0], ca.Raw) {
		t.Fatalf("issuers of a GDS-issued certificate: %d", len(got))
	}
	if issuersOf(other.Raw, []*x509.Certificate{ca}) != nil {
		t.Fatal("a certificate none of them signed is sent alone")
	}
}

// testCA is a self-signed CA certificate and its key.
func testCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key
}
