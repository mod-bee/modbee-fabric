// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/gds"
	"github.com/otfabric/go-opcua/gds/gdsserver"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// tlsPair is a TLS certificate for 127.0.0.1 and its PEM.
func tlsPair(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pemCert(der))
}

// opc.wss and opc.https endpoints, UA Binary and UA JSON, with the server's TLS certificate checked against the one
// the connection names.
func TestWebSocketAndHTTPSEndpoints(t *testing.T) {
	pair, pemText := tlsPair(t)
	wss, https := freePort(t), freePort(t)
	r := newRig(t, server.WebSocketEndPoint("127.0.0.1", wss), server.HTTPSEndPoint("127.0.0.1", https),
		server.TLSConfig(&tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}), server.EnableUAJSON())
	p := New("")
	for _, tc := range []struct{ url, encoding string }{
		{fmt.Sprintf("opc.wss://127.0.0.1:%d", wss), "binary"},
		{fmt.Sprintf("opc.wss://127.0.0.1:%d", wss), "json"},
		{fmt.Sprintf("opc.https://127.0.0.1:%d", https), "binary"},
		{fmt.Sprintf("opc.https://127.0.0.1:%d", https), "json"},
	} {
		t.Run(tc.url+"/"+tc.encoding, func(t *testing.T) {
			c := dialT(t, p, map[string]any{"endpointUrl": tc.url, "encoding": tc.encoding, "securityPolicy": "None", "tlsCertificate": pemText})
			if v := readOne(t, c, item(1, r.id("Speed"), pb.WireType_FLOAT64, nil)); v.GetD() != 1.5 {
				t.Fatalf("Speed = %v", v)
			}
		})
	}
	other, _ := tlsPair(t)
	_, otherPEM := other, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate[0]}))
	if _, err := p.Dial(context.Background(), fmt.Sprintf(`{"endpointUrl":"opc.wss://127.0.0.1:%d","securityPolicy":"None","tlsCertificate":%q}`, wss, otherPEM)); err == nil {
		t.Fatal("a TLS certificate other than the one named was accepted")
	}
}

// A connection whose certificate comes from a GDS: the gateway enrolls (a key it made, a certificate the GDS's CA
// issued), keeps it, and trusts the servers the GDS's trust list does — one with a certificate from the same CA.
func TestACertificateFromAGDS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	gdsCert, gdsKey, err := eccCertificate(t.TempDir(), "gds", "urn:modbee:test:gds", "nistP256")
	if err != nil {
		t.Fatal(err)
	}
	var g atomic.Pointer[gdsserver.GDS]
	gport := freePort(t)
	srv, err := server.New(server.EndPoint("127.0.0.1", gport), server.ApplicationIdentity(gdsCert, gdsKey), server.InsecureNoSecurity(),
		server.WithInsecureAcceptUntrustedClientCertificates(),
		server.EnableSecurity(ua.SecurityPolicyURIECCNistP256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
		server.WithUsernameValidator(func(u, p string) error {
			if u == "admin" && p == "pw" {
				return nil
			}
			return ua.StatusBadUserAccessDenied
		}),
		server.WithRoleMapper(func(tok ua.IdentityToken) []*ua.NodeID {
			return []*ua.NodeID{ua.RoleAuthenticatedUser.NodeID(), g.Load().DiscoveryAdminRole(), g.Load().CertificateAuthorityAdminRole()}
		}))
	if err != nil {
		t.Fatal(err)
	}
	gd, err := gdsserver.Attach(srv, gdsserver.Config{CertificateTypes: []*ua.NodeID{gds.EccNistP256ApplicationCertificateType}, AutoApprove: true})
	if err != nil {
		t.Fatal(err)
	}
	g.Store(gd)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stopApproving := make(chan struct{})
	t.Cleanup(func() { close(stopApproving); gd.Close(); _ = srv.Close() })
	go func() { // the administrator approves the data server's certificate request; the gateway's waits (below)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopApproving:
				return
			case <-tick.C:
				for _, r := range gd.Requests() {
					if r.ApplicationURI != appURI {
						_ = gd.ApproveRequest(ctx, r.ID, true)
					}
				}
			}
		}
	}()
	gdsURL := fmt.Sprintf("opc.tcp://127.0.0.1:%d", gport)

	// The data server's own certificate, from the same GDS.
	admin, err := opcua.GetEndpoints(ctx, gdsURL)
	if err != nil {
		t.Fatal(err)
	}
	var ep *ua.EndpointDescription
	for _, e := range admin {
		if e.SecurityPolicyURI == ua.SecurityPolicyURIECCNistP256 {
			ep = e
		}
	}
	ac, err := opcua.NewClient(gdsURL, opcua.Certificate(gdsCert), opcua.PrivateKeySigner(gdsKey), opcua.AuthUsername("admin", "pw"),
		opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeUserName), opcua.InsecureSkipVerify(), opcua.AutoReconnect(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := ac.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	dport := freePort(t)
	se, err := gds.NewPullClient(ac).Enroll(ctx, &gds.EnrollRequest{
		Record: &gds.ApplicationRecord{ApplicationURI: "urn:modbee:test:plc", ApplicationType: ua.ApplicationTypeServer,
			ApplicationNames: []*ua.LocalizedText{ua.NewLocalizedText("PLC")}, ProductURI: "urn:modbee:test",
			DiscoveryURLs: []string{fmt.Sprintf("opc.tcp://127.0.0.1:%d", dport)}},
		CertificateType: gds.EccNistP256ApplicationCertificateType, PollInterval: 100 * time.Millisecond,
	})
	_ = ac.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := server.New(append(se.ServerOptions(), server.EndPoint("127.0.0.1", dport),
		server.EnableSecurity(ua.SecurityPolicyURIECCNistP256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeAnonymous))...)
	if err != nil {
		t.Fatal(err)
	}
	if err := ds.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ds.Close() })

	pki := t.TempDir()
	cfg := map[string]any{"endpointUrl": fmt.Sprintf("opc.tcp://127.0.0.1:%d", dport), "securityPolicy": "ECC_nistP256",
		"certificateSource": "gds", "gdsEndpointUrl": gdsURL, "gdsUsername": "admin", "gdsPassword": "pw"}
	raw, _ := json.Marshal(cfg)
	// Until the administrator approves it, each attempt waits for the gateway's one request and says so.
	gatewayRequests := func() (ids []string) {
		for _, r := range gd.Requests() {
			if r.ApplicationURI == appURI {
				ids = append(ids, r.ID)
			}
		}
		return ids
	}
	for range 2 {
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := New(pki).Dial(wctx, string(raw))
		wcancel()
		if err == nil || !strings.Contains(err.Error(), "approves the gateway's request") {
			t.Fatalf("a request not yet approved: %v", err)
		}
	}
	waiting := gatewayRequests()
	if len(waiting) != 1 {
		t.Fatalf("the gateway's requests: %v, want one it waits for", waiting)
	}
	if err := gd.ApproveRequest(ctx, waiting[0], true); err != nil {
		t.Fatal(err)
	}
	c := dialT(t, New(pki), cfg)
	if _, err := c.Read(ctx, []*pb.Item{item(1, "i=2258", pb.WireType_DATETIME, nil)}); err != nil {
		t.Fatal(err)
	}
	// Kept: a second connection uses the same certificate without asking the GDS (now refusing everyone).
	first := enrollKept(t, pki)
	_ = srv.Close()
	dialT(t, New(pki), cfg)
	if enrollKept(t, pki) != first {
		t.Fatal("enrolled again")
	}
}

func enrollKept(t *testing.T, pki string) string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(pki, "gds", "*-nistP256.der"))
	if len(matches) != 1 {
		t.Fatalf("enrolled certificates kept: %v", matches)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
