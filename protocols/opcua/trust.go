// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/otfabric/go-opcua/uapolicy"
)

// A server's certificate is trusted on first use: the first one an endpoint presents is kept, in
// <pkiDir>/trusted/<endpoint>.der (only in memory when there is no pkiDir), and from then on the endpoint must present
// that one. A different certificate is refused — the server was replaced or re-certified, or another one answers in its
// place — until the file is removed, when the next certificate is trusted in its turn.
var (
	trustMu  sync.Mutex
	inMemory = map[string][]byte{}
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

// trustFile is where an endpoint's trusted certificate is kept: its host and port, readable, and a hash of the whole
// URL, so two endpoints on one host stay apart.
func (p *Protocol) trustFile(endpointURL string) string {
	endpointURL, family, _ := strings.Cut(endpointURL, "\x00")
	host := endpointURL
	if u, err := url.Parse(endpointURL); err == nil && u.Host != "" {
		host = u.Host
	}
	sum := sha256.Sum256([]byte(endpointURL))
	name := strings.Trim(unsafeName.ReplaceAllString(host, "-"), "-") + fmt.Sprintf("-%x", sum[:4])
	if family != "" && family != "rsa" {
		name += "-" + family
	}
	name += ".der"
	return filepath.Join(p.pkiDir, "trusted", name)
}

// fingerprint is a certificate's SHA-256, as an operator compares it with the server's own (AB:CD:…).
func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// trust is the certificate an endpoint presents, once it is the one trusted for it (kept now when it is the first). A
// server has a certificate per key family (RSA, and one per ECC curve), each trusted on its own.
func (p *Protocol) trust(endpointURL string, der []byte) (*x509.Certificate, error) {
	where := endpointURL
	if key, err := uapolicy.CertificatePublicKey(der); err == nil {
		if fam := familyOfKey(key); fam != "rsa" {
			endpointURL += "\x00" + fam
		}
	}
	if len(der) == 0 {
		return nil, errors.New("the server's endpoint has no certificate to secure the connection with")
	}
	cert, err := uapolicy.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("the server's certificate: %w", err)
	}
	trustMu.Lock()
	defer trustMu.Unlock()
	var kept []byte
	file := ""
	if p.pkiDir == "" {
		kept = inMemory[endpointURL]
	} else {
		file = p.trustFile(endpointURL)
		if b, err := os.ReadFile(file); err == nil {
			kept = b
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the trusted certificate of %s: %w", where, err)
		}
	}
	switch {
	case kept == nil:
		if file == "" {
			inMemory[endpointURL] = bytes.Clone(der)
		} else {
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(file, der, 0o600); err != nil {
				return nil, err
			}
		}
	case !bytes.Equal(kept, der):
		next := fmt.Sprintf("remove %s to trust the new one", file)
		if file == "" {
			next = "the gateway trusts the new one once it restarts"
		}
		return nil, fmt.Errorf("the server at %s presents a different certificate (SHA-256 %s) from the one trusted when it was first "+
			"reached (%s): if the server was replaced or re-certified, %s", where, fingerprint(der), fingerprint(kept), next)
	}
	return cert, nil
}
