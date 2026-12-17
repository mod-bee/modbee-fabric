// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A server role's TLS of IEC 62351-3 keeps its certificates in its PKI folder:
//   - own/cert.pem, own/key.pem: the gateway's TLS certificate, made at the first start with TLS;
//   - trusted/certs: the clients' certificates an administrator trusted (or an authority's: a client whose
//     certificate it signed is trusted too); rejected/: one that tried and was refused, for an administrator to trust
//     (core moves it to trusted/certs). The folders are read at each connection, so a trust takes effect at once.

// OwnCertificate is the gateway's TLS certificate and key, made (self-signed, ten years) when there is none: ECDSA
// P-256, or RSA of rsaBits bits when it is not 0 (for a protocol whose peers check an RSA key's length).
func OwnCertificate(pki string, rsaBits int) (tls.Certificate, error) {

	dir := filepath.Join(pki, "own")
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		return c, nil
	}
	var key crypto.Signer
	var err error
	if rsaBits > 0 {
		key, err = rsa.GenerateKey(rand.Reader, rsaBits)
	} else {
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	if err != nil {
		return tls.Certificate{}, err
	}
	host, _ := os.Hostname()
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "ModBee gateway " + host, Organization: []string{"ModBee"}},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(certFile, keyFile)
}

// TrustStore decides which clients may open a TLS connection: one whose certificate is in <pki>/trusted/certs, or
// signed by an authority there, may; any other is refused and filed in <pki>/rejected. Peer names the clients in its
// log ("controlling station"), Where the card an administrator trusts them on ("Drivers > IEC 60870-5 > IEC 104 server").
type TrustStore struct {
	pki         string
	logf        func(string, ...any)
	peer, where string
	mu          sync.Mutex
}

func (t *TrustStore) trustedDir() string  { return filepath.Join(t.pki, "trusted", "certs") }
func (t *TrustStore) rejectedDir() string { return filepath.Join(t.pki, "rejected") }

// certificatesIn are the certificates of a folder's .der and .pem files.
func certificatesIn(dir string) []*x509.Certificate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []*x509.Certificate
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if e.IsDir() || !(strings.HasSuffix(name, ".der") || strings.HasSuffix(name, ".pem")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if blk, _ := pem.Decode(raw); blk != nil {
			raw = blk.Bytes
		}
		if c, err := x509.ParseCertificate(raw); err == nil {
			out = append(out, c)
		}
	}
	return out
}

// unsafeName keeps a file name to what core accepts for a certificate's name.
var unsafeName = regexp.MustCompile(`[^\w.\- ()@]+`)

// pool is every certificate an administrator trusts (<pki>/trusted/certs), for TLS to verify a client's chain
// against: a client's own certificate, or the authority that signed it.
func (t *TrustStore) pool() *x509.CertPool {
	t.mu.Lock()
	defer t.mu.Unlock()
	roots := x509.NewCertPool()
	for _, c := range certificatesIn(t.trustedDir()) {
		roots.AddCert(c)
	}
	return roots
}

// Refused files the certificate of a client whose TLS handshake failed on it in <pki>/rejected, where an
// administrator trusts it (once; it is refused again until then).
func (t *TrustStore) Refused(err error) {
	var ve *tls.CertificateVerificationError
	if !errors.As(err, &ve) || len(ve.UnverifiedCertificates) == 0 {
		return
	}
	leaf := ve.UnverifiedCertificates[0]
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range certificatesIn(t.rejectedDir()) {
		if bytes.Equal(c.Raw, leaf.Raw) {
			return
		}
	}
	sum := sha256.Sum256(leaf.Raw)
	thumb := strings.ToUpper(hex.EncodeToString(sum[:]))
	cn := strings.TrimSpace(unsafeName.ReplaceAllString(leaf.Subject.CommonName, "_"))
	if cn == "" {
		cn = "client"
	}
	name := cn + " (" + thumb[:16] + ").der"
	if err := os.MkdirAll(t.rejectedDir(), 0o700); err == nil {
		if err := os.WriteFile(filepath.Join(t.rejectedDir(), name), leaf.Raw, 0o600); err != nil {
			t.logf("could not file the refused certificate of %s: %v", leaf.Subject.CommonName, err)
		}
	}
	t.logf("refused the %s %s (%s…): not trusted yet; an administrator trusts it in %s", t.peer, leaf.Subject.CommonName, thumb[:16], t.where)
}

// TLSConfig is IEC 62351-3's TLS: the gateway's certificate, and the client's required and verified by TLS itself
// against the trusted certificates as they are at each handshake, TLS 1.2 at least. The trust store files the clients
// it refuses (TrustStore.Refused, from the server's handshake failures).
func TLSConfig(pki, peer, where string, rsaBits int, logf func(string, ...any)) (*tls.Config, *TrustStore, error) {
	if pki == "" {
		return nil, nil, errors.New("no PKI folder: TLS needs one for its certificates")
	}
	own, err := OwnCertificate(pki, rsaBits)
	if err != nil {
		return nil, nil, fmt.Errorf("the gateway's TLS certificate: %w", err)
	}
	ts := &TrustStore{pki: pki, logf: logf, peer: peer, where: where}
	base := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{own}, ClientAuth: tls.RequireAndVerifyClientCert}
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		c := base.Clone()
		c.GetConfigForClient = nil
		c.ClientCAs = ts.pool()
		return c, nil
	}
	return base, ts, nil
}

// PeerName is the common name of a TLS connection's client, or "".
func PeerName(st tls.ConnectionState) string {
	if len(st.PeerCertificates) == 0 {
		return ""
	}
	return st.PeerCertificates[0].Subject.CommonName
}
