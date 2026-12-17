// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type appCert struct {
	der []byte
	key *rsa.PrivateKey
}

var (
	appCertsMu sync.Mutex
	appCerts   = map[string]appCert{}
)

// ApplicationCertificate is one of the gateway's OPC UA application instance certificates (self-signed RSA 2048, ten
// years, the application URI and this host's names in its subject alternative name): <dir>/<name>.der with its key in
// <dir>/<name>.key, made and saved there when missing. An empty dir keeps a new one in memory only.
func ApplicationCertificate(dir, name, uri string) ([]byte, *rsa.PrivateKey, error) {
	appCertsMu.Lock()
	defer appCertsMu.Unlock()
	cacheKey := dir + "\x00" + name
	if c, ok := appCerts[cacheKey]; ok {
		return c.der, c.key, nil
	}
	crtPath, keyPath := filepath.Join(dir, name+".der"), filepath.Join(dir, name+".key")
	if dir != "" {
		if der, err := os.ReadFile(crtPath); err == nil {
			if kb, err := os.ReadFile(keyPath); err == nil {
				if blk, _ := pem.Decode(kb); blk != nil {
					if key, err := parseRSAKey(blk.Bytes); err == nil {
						appCerts[cacheKey] = appCert{der, key}
						return der, key, nil
					}
				}
			}
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return nil, nil, err
	}
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "ModBee Gateway " + host, Organization: []string{"ModBee"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{u},
		DNSNames:              []string{host, "localhost"},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.WriteFile(crtPath, der, 0o644)
			_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
		}
	}
	appCerts[cacheKey] = appCert{der, key}
	return der, key, nil
}
