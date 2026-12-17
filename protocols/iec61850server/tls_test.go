// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// clientPair is a client's self-signed certificate and key.
func clientPair(t *testing.T, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// MMS over TLS: the gateway makes its certificate; a client is refused and filed in rejected/ until it is trusted
// (moved to trusted/certs, as core does), then it reads; a client without a certificate is refused.
func TestMMSOverTLSServesATrustedClientOnly(t *testing.T) {
	hub(t)
	dir, port := t.TempDir(), freePort(t)
	s := New(&fakeCore{}, dir, port, "1.2.3", t.Logf)
	cfg := interopMap()
	cfg.TLS = true
	if err := s.SetConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.SetValues([]northbound.Value{{ID: "totw", V: 12.5, Q: 192}})
	own, err := tls.LoadX509KeyPair(filepath.Join(dir, "pki", "own", "cert.pem"), filepath.Join(dir, "pki", "own", "key.pem"))
	if err != nil {
		t.Fatalf("the gateway's certificate: %v", err)
	}
	leaf, _ := x509.ParseCertificate(own.Certificate[0])
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	pair := clientPair(t, "station 7")
	dial := func(certs []tls.Certificate) (*iec.Client, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tc := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: certs, ServerName: leaf.DNSNames[0]}
		return iec.Dial(ctx, "127.0.0.1:"+strconv.Itoa(port), iec.DialOptions{ISO: []iso.Option{iso.WithTLSConfig(tc)}})
	}
	read := func(c *iec.Client) error {
		_, err := c.ReadRaw(context.Background(), ref(t, ld+"/MMXU1.TotW.mag.f[MX]"))
		return err
	}
	if c, err := dial([]tls.Certificate{pair}); err == nil {
		if read(c) == nil {
			t.Fatal("an untrusted client read")
		}
		_ = c.Close(context.Background())
	}
	var filed []os.DirEntry
	waitFor(t, "the refused certificate filed", func() bool {
		filed, _ = os.ReadDir(filepath.Join(dir, "pki", "rejected"))
		return len(filed) == 1
	})
	trusted := filepath.Join(dir, "pki", "trusted", "certs")
	if err := os.MkdirAll(trusted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "pki", "rejected", filed[0].Name()), filepath.Join(trusted, filed[0].Name())); err != nil {
		t.Fatal(err)
	}
	c, err := dial([]tls.Certificate{pair})
	if err != nil {
		t.Fatalf("a trusted client: %v", err)
	}
	defer c.Close(context.Background())
	if err := read(c); err != nil {
		t.Fatalf("a trusted client's read: %v", err)
	}
	if !s.Status().TLS {
		t.Fatal("the status does not say TLS")
	}
	if c, err := dial(nil); err == nil {
		if read(c) == nil {
			t.Fatal("a client without a certificate read")
		}
		_ = c.Close(context.Background())
	}
}

// A control gated by a CILO and an RSYN node: refused while the interlocking blocks it (EnaCls off), refused after
// waiting for the synchrocheck (Rel off), taken once both release it; none of the refused ones reach core.
func TestAControlWaitsForItsInterlockingAndSynchrocheck(t *testing.T) {
	hub(t)
	core := &fakeCore{}
	pt := func(id, ln, do, cdc string) Point {
		return Point{TagID: id, Path: "Bay/" + id, DataType: "bool", LD: "InteropLD", LN: ln, DO: do, CDC: cdc}
	}
	cfg := interopMap()
	brk := pt("brk", "GGIO1", "SPCSO4", "SPC")
	brk.CtlModel, brk.Interlock, brk.Synchrocheck = "direct-normal", "CILO1", "RSYN1"
	cfg.Points = append(cfg.Points, pt("cls", "CILO1", "EnaCls", "SPS"), pt("opn", "CILO1", "EnaOpn", "SPS"), pt("rel", "RSYN1", "Rel", "SPS"), brk)
	s, c := serve(t, core, cfg)
	set := func(cls, rel bool) {
		s.SetValues([]northbound.Value{{ID: "cls", V: cls, Q: 192}, {ID: "opn", V: true, Q: 192}, {ID: "rel", V: rel, Q: 192}, {ID: "brk", V: false, Q: 192}})
	}
	operate := func(n uint8) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO4"), iec.OperateParams{CtlVal: mms.NewBoolean(true), CtlNum: n, Check: iec.CheckInterlockCheck | iec.CheckSynchroCheck})
	}
	cause := func(err error) iec.AddCause {
		var ce *iec.ControlError
		if errors.As(err, &ce) {
			return ce.AddCause
		}
		return iec.AddCauseUnknown
	}
	set(false, false)
	if err := operate(1); cause(err) != iec.AddCauseBlockedByInterlocking {
		t.Fatalf("close with EnaCls off: %v", err)
	}
	set(true, false)
	if err := operate(2); cause(err) != iec.AddCauseBlockedBySynchrocheck {
		t.Fatalf("close with Rel off: %v", err)
	}
	if w := core.taken(); len(w) != 0 {
		t.Fatalf("refused closes reached core: %v", w)
	}
	set(true, true)
	if err := operate(3); err != nil {
		t.Fatalf("close with both released: %v", err)
	}
	waitFor(t, "the close in core", func() bool { return len(core.taken()) == 1 })
}
