// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

// Modbus/TCP Security (MBAPS, TLS with client certificates): the server shows its own certificate (made at the first
// TLS start under <pki>/own, kept after) and lets in only a client whose certificate the client CA an administrator
// uploads has signed. The certificate's Modbus Role (OID 1.3.6.1.4.1.50316.802.1) decides what each request may do: a
// read-write role reads and writes, a read-only role reads, any other role (or none) is refused. Each refusal is
// counted and in the gateway's log.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
)

// Security is how the server takes clients over TLS (zero: plain Modbus TCP).
type Security struct {
	TLS bool
	// PKI is the folder of the server's own certificate (own/) and the client CA core writes (clients-ca.pem).
	PKI string
	// ReadWrite and ReadOnly are the Modbus roles of client certificates that may read and write, and only read.
	ReadWrite, ReadOnly []string
}

var pkiMu sync.Mutex

// errRole refuses a request its client's role may not make.
var errRole = errors.New("the client's role may not")

// ownCertificate is the server's TLS certificate, made (ECDSA P-256, self-signed, for this host's names and
// addresses) when there is none.
func ownCertificate(pki string, logf func(string, ...any)) (tls.Certificate, error) {
	pkiMu.Lock()
	defer pkiMu.Unlock()
	own := filepath.Join(pki, "own")
	certFile, keyFile := filepath.Join(own, "cert.pem"), filepath.Join(own, "key.pem")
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
		SerialNumber: serial, Subject: pkix.Name{CommonName: "ModBee Modbus " + host, Organization: []string{"ModBee"}},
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
	if err := os.MkdirAll(own, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	logf("made the TLS certificate of the Modbus server (%s)", tmpl.Subject.CommonName)
	return tls.LoadX509KeyPair(certFile, keyFile)
}

// clientCAs is the client CA core wrote.
func clientCAs(pki string) (*x509.CertPool, error) {
	b, err := os.ReadFile(filepath.Join(pki, "clients-ca.pem"))
	if err != nil {
		return nil, fmt.Errorf("no client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, errors.New("the client CA is not a PEM certificate")
	}
	return pool, nil
}

// authorizer decides each request of a TLS client by its certificate's role.
func (s *Server) authorizer(sec Security) gomodbus.RequestAuthorizer {
	return gomodbus.RequestAuthorizerFunc(func(_ context.Context, req *gomodbus.AuthorizationRequest) error {
		role := req.ClientRole
		switch {
		case slices.Contains(sec.ReadWrite, role):
			return nil
		case slices.Contains(sec.ReadOnly, role) && (req.Access == gomodbus.AccessRead || req.Access == gomodbus.AccessDiagnostic):
			return nil
		}
		s.st.Refuse()
		what := "a request"
		switch req.Access {
		case gomodbus.AccessWrite, gomodbus.AccessReadWrite:
			what = "a write"
		case gomodbus.AccessRead:
			what = "a read"
		}
		shown := role
		if shown == "" {
			shown = "no role"
			if req.ClientRoleErr != nil {
				shown = "an unusable role"
			}
		}
		s.Fail("refused %s (function %d) of %s: its certificate has %s", what, req.FunctionCode, hostOf(req.ClientAddr), shown)
		return errRole
	})
}
