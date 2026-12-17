// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // an OPC UA certificate's thumbprint is its SHA-1: a name, not a check
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/otfabric/go-opcua/ua"
)

// trustStore decides which client applications may open a secure channel: a certificate in <pki>/trusted/certs may,
// any other is refused and filed in <pki>/rejected, where core lists it for an administrator to trust (core moves it
// to trusted/certs) or remove. The folders are read at each channel opened, so a trust takes effect at once.
type trustStore struct {
	pki  string
	logf func(string, ...any)
	mu   sync.Mutex
}

func (t *trustStore) trustedDir() string  { return filepath.Join(t.pki, "trusted", "certs") }
func (t *trustStore) rejectedDir() string { return filepath.Join(t.pki, "rejected") }

// certificatesIn are the DER certificates (or revocation lists) of a folder's .der, .pem and .crl files.
func certificatesIn(dir string) [][]byte {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out [][]byte
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if e.IsDir() || !pkiFile(name) {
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

// validate is the server's ClientCertificateValidator.
func (t *trustStore) validate(chain []byte) error {
	certs, err := x509.ParseCertificates(chain)
	if err != nil || len(certs) == 0 {
		return ua.StatusBadCertificateInvalid
	}
	leaf := certs[0]
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, der := range certificatesIn(t.trustedDir()) {
		if bytes.Equal(der, leaf.Raw) {
			return nil
		}
	}
	for _, der := range certificatesIn(t.rejectedDir()) {
		if bytes.Equal(der, leaf.Raw) {
			return ua.StatusBadCertificateUntrusted
		}
	}
	t.fileRejectedLocked(leaf)
	return ua.StatusBadCertificateUntrusted
}

// certificateName is the file name of a certificate in the PKI folder: its common name and SHA-1 thumbprint.
func certificateName(c *x509.Certificate) (name, thumb string) {
	sum := sha1.Sum(c.Raw) //nolint:gosec // see the import
	thumb = strings.ToUpper(hex.EncodeToString(sum[:]))
	cn := strings.TrimSpace(unsafeName.ReplaceAllString(c.Subject.CommonName, "_"))
	if cn == "" {
		cn = "client"
	}
	return cn + " (" + thumb + ").der", thumb
}

// fileRejected files a refused client certificate in <pki>/rejected, once, unless core has trusted it since (the
// server takes the folder's trust list on its next settings round).
func (t *trustStore) fileRejected(der []byte) {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, had := range append(certificatesIn(t.rejectedDir()), certificatesIn(t.trustedDir())...) {
		if bytes.Equal(had, leaf.Raw) {
			return
		}
	}
	t.fileRejectedLocked(leaf)
}

func (t *trustStore) fileRejectedLocked(leaf *x509.Certificate) {
	name, thumb := certificateName(leaf)
	if err := os.MkdirAll(t.rejectedDir(), 0o700); err == nil {
		if err := os.WriteFile(filepath.Join(t.rejectedDir(), name), leaf.Raw, 0o600); err != nil {
			t.logf("could not file the refused certificate of %s: %v", leaf.Subject.CommonName, err)
		}
	}
	t.logf("refused the client %s (%s…): not trusted yet; an administrator trusts it in Drivers > OPC UA > OPC UA server", leaf.Subject.CommonName, thumb[:16])
}
