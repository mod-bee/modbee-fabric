// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipserver

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The TLS transport's certificates, under the folder core gives (<data>/ethernetip-server/pki): the server's own in
// own/ (made at the first TLS start, kept after), client certificates an administrator trusts in trusted/certs, and
// any other client's filed in rejected/, where core lists it to be trusted (moved to trusted/certs) or removed. The
// folders are read at each handshake, so a trust takes effect at once.

func (s *Server) ownDir() string      { return filepath.Join(s.pki, "own") }
func (s *Server) trustedDir() string  { return filepath.Join(s.pki, "trusted", "certs") }
func (s *Server) rejectedDir() string { return filepath.Join(s.pki, "rejected") }

var pkiMu sync.Mutex

// tlsConfig is the TLS listener's configuration: the server's certificate and, when clients must show one, only the
// trusted ones let in.
func (s *Server) tlsConfig(clientCerts bool) (*tls.Config, error) {
	if s.pki == "" {
		return nil, errors.New("TLS needs a folder for its certificates (MODBEE_ETHERNETIP_PKI)")
	}
	own, err := s.ownCertificate()
	if err != nil {
		return nil, fmt.Errorf("the server's certificate: %w", err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{own}, MinVersion: tls.VersionTLS12}
	if clientCerts {
		cfg.ClientAuth = tls.RequireAnyClientCert
		cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error { return s.trusted(raw) }
	}
	return cfg, nil
}

// ownCertificate is the server's certificate, made (ECDSA P-256, self-signed, for this host's name and addresses)
// when there is none.
func (s *Server) ownCertificate() (tls.Certificate, error) {
	pkiMu.Lock()
	defer pkiMu.Unlock()
	certFile, keyFile := filepath.Join(s.ownDir(), "cert.pem"), filepath.Join(s.ownDir(), "key.pem")
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "modbee-gateway"
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "ModBee EtherNet/IP " + host, Organization: []string{"ModBee"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{host, "localhost"},
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				tmpl.IPAddresses = append(tmpl.IPAddresses, n.IP)
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.MkdirAll(s.ownDir(), 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	s.log("made the TLS certificate of the EtherNet/IP server (%s)", tmpl.Subject.CommonName)
	return tls.LoadX509KeyPair(certFile, keyFile)
}

// certificatesIn are the DER certificates of a folder's .der and .pem files.
func certificatesIn(dir string) [][]byte {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out [][]byte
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
		out = append(out, raw)
	}
	return out
}

// unsafeName keeps a file name to what core accepts for a certificate's name.
var unsafeName = regexp.MustCompile(`[^\w.\- ()@]+`)

// errUntrusted refuses a client whose certificate an administrator has not trusted.
var errUntrusted = errors.New("the client certificate is not trusted")

// trusted lets a client in when its certificate is in trusted/certs; any other is filed in rejected/.
func (s *Server) trusted(raw [][]byte) error {
	if len(raw) == 0 {
		return errUntrusted
	}
	leaf, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return errUntrusted
	}
	pkiMu.Lock()
	defer pkiMu.Unlock()
	for _, der := range certificatesIn(s.trustedDir()) {
		if bytes.Equal(der, leaf.Raw) {
			return nil
		}
	}
	for _, der := range certificatesIn(s.rejectedDir()) {
		if bytes.Equal(der, leaf.Raw) {
			return errUntrusted
		}
	}
	sum := sha256.Sum256(leaf.Raw)
	thumb := strings.ToUpper(hex.EncodeToString(sum[:8]))
	cn := strings.TrimSpace(unsafeName.ReplaceAllString(leaf.Subject.CommonName, "_"))
	if cn == "" {
		cn = "client"
	}
	if err := os.MkdirAll(s.rejectedDir(), 0o700); err == nil {
		block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})
		if err := os.WriteFile(filepath.Join(s.rejectedDir(), cn+" ("+thumb+").pem"), block, 0o600); err != nil {
			s.log("could not file the refused certificate of %s: %v", leaf.Subject.CommonName, err)
		}
	}
	s.st.Refuse()
	s.Fail("refused the client %s (%s): not trusted yet; an administrator trusts it in Drivers > EtherNet/IP > EtherNet/IP server", leaf.Subject.CommonName, thumb)
	return errUntrusted
}
