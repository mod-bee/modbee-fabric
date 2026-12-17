// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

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
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/ocpptest"
)

// pki is a CA, the gateway's certificate and two stations' (CP1, CP2), as PEM.
type pki struct {
	ca, gwCert, gwKey string
	pool              *x509.CertPool
	stations          map[string]tls.Certificate
}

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
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
		kder, _ := x509.MarshalECPrivateKey(k)
		return pemOf("CERTIFICATE", der), pemOf("EC PRIVATE KEY", kder)
	}
	p := pki{ca: pemOf("CERTIFICATE", caDER), pool: x509.NewCertPool(), stations: map[string]tls.Certificate{}}
	p.pool.AddCert(ca)
	p.gwCert, p.gwKey = leaf(2, "gateway")
	for i, id := range []string{"CP1", "CP2"} {
		c, k := leaf(int64(3+i), id)
		p.stations[id], _ = tls.X509KeyPair([]byte(c), []byte(k))
	}
	return p
}

func (p pki) config(security string) string {
	raw, _ := json.Marshal(map[string]any{"security": security, "password": "station-password", "certPem": p.gwCert, "keyPem": p.gwKey, "caPem": p.ca})
	return string(raw)
}

// Security profile 2: TLS, and the station's password.
func TestSecurityProfile2(t *testing.T) {
	p := newPKI(t)
	h := start(t, ocpp.V201, p.config("tls"), ocpptest.NewRecorder(),
		client.WithTLS(&tls.Config{RootCAs: p.pool, ServerName: "gateway", MinVersion: tls.VersionTLS12}), client.WithBasicAuth("CP1", "station-password"))
	h.send("BootNotification", `{"reason":"PowerUp","chargingStation":{"vendorName":"Acme","model":"TLS"}}`)
	if v := h.read("CP1/boot/model", pb.WireType_STRING); v != "TLS" {
		t.Fatalf("boot/model %v", v)
	}
}

// Security profile 3: TLS both ways, the station named by its certificate; a station whose certificate names another
// identity is refused.
func TestSecurityProfile3(t *testing.T) {
	p := newPKI(t)
	clientTLS := func(id string) *tls.Config {
		return &tls.Config{RootCAs: p.pool, ServerName: "gateway", MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{p.stations[id]}}
	}
	h := start(t, ocpp.V16, p.config("mtls"), ocpptest.NewRecorder(), client.WithTLS(clientTLS("CP1")))
	h.send("BootNotification", `{"chargePointVendor":"Acme","chargePointModel":"mTLS"}`)
	if v := h.read("CP1/boot/model", pb.WireType_STRING); v != "mTLS" {
		t.Fatalf("boot/model %v", v)
	}
	// CP2's certificate, CP1's identity.
	cl, err := client.New(fmt.Sprintf("wss://%s/ocpp/CP1x", h.conn().ep.addr), client.WithHandler(ocpp.V16, ocpptest.NewRecorder()), client.WithTLS(clientTLS("CP2")))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cl.Connect(ctx); err == nil {
		t.Fatal("a certificate of another station was let in")
	}
	_ = cl.Close()
}
