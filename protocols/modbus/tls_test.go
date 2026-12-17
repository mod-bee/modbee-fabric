// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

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
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// pki is a CA and the certificates it signed, as PEM.
type pki struct {
	ca   *x509.Certificate
	key  *ecdsa.PrivateKey
	caPE string
}

func newCA(t *testing.T, name string) *pki {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	return &pki{ca: ca, key: key, caPE: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue signs a certificate for a server (its IP) or a client; it comes back as PEM and as a tls.Certificate.
func (p *pki) issue(t *testing.T, server bool) (string, string, tls.Certificate) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "modbus"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if server {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, keyPEM, pair
}

// Modbus/TCP Security: both ends authenticated — the device by the CA the connection names, the gateway by the
// certificate it presents.
func TestModbusTCPSecurity(t *testing.T) {
	ca := newCA(t, "plant CA")
	_, _, srv := ca.issue(t, true)
	clients := x509.NewCertPool()
	clients.AddCert(ca.ca)
	_, addr := serve(t, "tcp+tls", &srv, clients)
	certPEM, keyPEM, _ := ca.issue(t, false)
	cfg := with(hostPort(addr), "transport", "tls", "caPem", ca.caPE, "certPem", certPEM, "keyPem", keyPEM)
	c := dialTo(t, TCP(), cfg)
	if v := readAll(t, c, item(1, "device-id:vendor-name", pb.WireType_STRING)); v[0] != "ModBee" {
		t.Fatalf("over TLS: %v", v)
	}

	// A gateway certificate the device does not trust, and a device the gateway's CA did not sign, get nowhere.
	other := newCA(t, "someone else")
	oc, ok, _ := other.issue(t, false)
	for name, bad := range map[string]map[string]any{
		"an untrusted gateway": with(cfg, "certPem", oc, "keyPem", ok),
		"an untrusted device":  with(cfg, "caPem", other.caPE),
	} {
		js, _ := json.Marshal(bad)
		conn, err := TCP().Dial(context.Background(), string(js))
		if err == nil {
			_, err = conn.Read(context.Background(), []*pb.Item{item(1, "holding-register:1", pb.WireType_UINT16)})
			_ = conn.Close()
		}
		if err == nil {
			t.Errorf("%s was let in", name)
		}
	}
	for _, missing := range []string{"caPem", "certPem", "keyPem"} {
		js, _ := json.Marshal(with(cfg, missing, ""))
		if _, err := TCP().Dial(context.Background(), string(js)); err == nil || !strings.Contains(err.Error(), "Security needs") {
			t.Errorf("without %s: %v", missing, err)
		}
	}
}
