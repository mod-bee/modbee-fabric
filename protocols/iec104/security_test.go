// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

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
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/sec"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// selfSigned is a certificate for 127.0.0.1 and its key, as PEM.
func selfSigned(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
}

// TLS (IEC 62351-3), mutual: the station's certificate checked against the CA given, the gateway's presented.
func TestTLS(t *testing.T) {
	stCert, stKey := selfSigned(t, "station")
	gwCert, gwKey := selfSigned(t, "gateway")
	pair, _ := tls.X509KeyPair(stCert, stKey)
	clients := x509.NewCertPool()
	clients.AppendCertsFromPEM(gwCert)
	cfg := &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: clients, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	st := startStationOn(t, func(ln net.Listener) net.Listener { return tls.NewListener(ln, cfg) })
	c := dialStation(t, st.port(), map[string]any{"tls": true, "caPem": string(stCert), "certPem": string(gwCert), "keyPem": string(gwKey)})
	if v := readOne(t, c, item(1, "47/11", pb.WireType_FLOAT32)); v.GetD() != 20.5 {
		t.Fatalf("over TLS: %v", v)
	}
	if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "TLS") {
		t.Fatalf("identity %q %v", id, err)
	}
	// A station whose certificate the gateway does not trust is not connected to.
	other, _ := selfSigned(t, "someone else")
	if _, err := New().Dial(context.Background(), fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"tls":true,"caPem":%q,"certPem":%q,"keyPem":%q,"timeoutMs":2000}`,
		st.port(), other, gwCert, gwKey)); err == nil {
		t.Fatal("an untrusted station was connected to")
	}
}

func pemOf(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

func keyPemOf(t *testing.T, id *sec.Identity) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(id.Key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// Secure authentication (IEC 62351-5 with IEC TS 60870-5-7): an authority signs both stations' certificates; the
// gateway trusts the authority, associates as AIM 7 and protects its data with AES-256-GCM.
func TestSecureAuthentication(t *testing.T) {
	authority, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "authority"}, CA: true})
	if err != nil {
		t.Fatal(err)
	}
	stationID, _ := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station 47"}, Issuer: authority})
	gatewayID, _ := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "gateway"}, Issuer: authority})
	trust := sec.Trust{Authorities: []*x509.Certificate{authority.Certificate}}
	st := startStation(t, server.WithSecurity(func(_ string, aim uint16) (*sec.Endpoint, error) {
		if aim != 7 {
			return nil, fmt.Errorf("no association for %d", aim)
		}
		return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 7, Identity: stationID, Trust: trust, CommonAddr: 47})
	}))
	secure := map[string]any{"secure": true, "associationId": 7, "secCertPem": pemOf(gatewayID.Certificate), "secKeyPem": keyPemOf(t, gatewayID),
		"secTrustPem": pemOf(authority.Certificate), "secData": "aes-256-gcm"}
	c := dialStation(t, st.port(), secure)
	if v := readOne(t, c, item(1, "47/11", pb.WireType_FLOAT32)); v.GetD() != 20.5 {
		t.Fatalf("secure read: %v", v)
	}
	if s := writeOne(c, item(2, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}}); !s.GetOk() {
		t.Fatalf("secure command: %s", s.GetError())
	}
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "secure authentication") {
		t.Fatalf("identity %q", id)
	}
	// Another association ID is refused by the station.
	secure["associationId"] = 8
	raw := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":2000,"secure":true,"associationId":8,"secCertPem":%q,"secKeyPem":%q,"secTrustPem":%q}`,
		st.port(), secure["secCertPem"], secure["secKeyPem"], secure["secTrustPem"])
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if c2, err := New().Dial(ctx, raw); err == nil {
		_ = c2.Close()
		t.Fatal("an association the station does not know was made")
	}
}

// A redundancy group: two paths to the station; when the one with data transfer goes, the other takes over.
func TestARedundancyGroupTakesOver(t *testing.T) {
	a, b := startStation(t), startStation(t)
	c := dialStation(t, a.port(), map[string]any{"backupHosts": fmt.Sprintf("127.0.0.1:%d", b.port())})
	if v := readOne(t, c, item(1, "47/11", pb.WireType_FLOAT32)); v.GetD() != 20.5 {
		t.Fatalf("through the group: %v", v)
	}
	if id, _ := c.Identity(context.Background()); !strings.Contains(id, "redundancy group of 2 paths") {
		t.Fatalf("identity %q", id)
	}
	// A switchover moves data transfer to the other path and back; a connection of one path has none.
	id, _ := c.Identity(context.Background())
	if s := writeOne(c, item(3, "47/switchover", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: true}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	if after, _ := c.Identity(context.Background()); after == id {
		t.Fatalf("still on the same path after a switchover: %s", after)
	}
	single := dialStation(t, b.port(), nil)
	if s := writeOne(single, item(4, "47/switchover", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: true}}); s.GetOk() {
		t.Fatal("a connection of one path switched over")
	}
	_ = a.srv.Close()
	eventually(t, "the backup path commanding the station", func() bool {
		return writeOne(c, item(2, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}}).GetOk() && len(b.received()) > 0
	})
	select {
	case err := <-c.(interface{ Failed() <-chan error }).Failed():
		t.Fatalf("the group failed with a path left: %v", err)
	default:
	}
}
