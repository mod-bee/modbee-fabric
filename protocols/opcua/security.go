// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ProtonMail/go-crypto/brainpool"
	"github.com/cloudflare/circl/sign/ed448"
	"github.com/otfabric/go-opcua/uapolicy"
)

// Policies are the security policies a connection may name, every one go-opcua's client speaks. Basic128Rsa15 and
// Basic256 are deprecated by the OPC Foundation but still what older servers offer.
var Policies = []string{
	"None", "Basic128Rsa15", "Basic256", "Basic256Sha256", "Aes128_Sha256_RsaOaep", "Aes256_Sha256_RsaPss",
	"ECC_nistP256", "ECC_nistP384", "ECC_nistP256_AesGcm", "ECC_nistP256_ChaChaPoly", "ECC_curve25519",
	"ECC_brainpoolP256r1", "ECC_brainpoolP384r1", "ECC_curve448",
}

// keyFamily is the kind of application instance key a policy takes: each ECC policy wants a key on its own curve.
func keyFamily(policy string) string {
	switch policy {
	case "ECC_nistP256", "ECC_nistP256_AesGcm", "ECC_nistP256_ChaChaPoly":
		return "nistP256"
	case "ECC_nistP384":
		return "nistP384"
	case "ECC_curve25519":
		return "curve25519"
	case "ECC_brainpoolP256r1":
		return "brainpoolP256r1"
	case "ECC_brainpoolP384r1":
		return "brainpoolP384r1"
	case "ECC_curve448":
		return "curve448"
	}
	return "rsa"
}

// familyOfKey is the key family of a certificate's public key.
func familyOfKey(k crypto.PublicKey) string {
	switch x := k.(type) {
	case *ecdsa.PublicKey:
		switch x.Curve.Params().Name {
		case "P-256":
			return "nistP256"
		case "P-384":
			return "nistP384"
		case "brainpoolP256r1":
			return "brainpoolP256r1"
		case "brainpoolP384r1":
			return "brainpoolP384r1"
		}
		return "ecdsa"
	case ed25519.PublicKey:
		return "curve25519"
	case ed448.PublicKey:
		return "curve448"
	}
	return "rsa"
}

func knownPolicy(policy string) bool {
	for _, p := range Policies {
		if p == policy {
			return true
		}
	}
	return false
}

// clientIdentity is the gateway's client certificate and key for a policy: the RSA one for the RSA policies, an ECC
// one per curve otherwise (<pkiDir>/client-<curve>.der and .key).
func (p *Protocol) clientIdentity(policy string) ([]byte, crypto.Signer, error) {
	fam := keyFamily(policy)
	if fam == "rsa" {
		der, key, err := p.clientCert()
		return der, key, err
	}
	return eccCertificate(p.pkiDir, "client-"+fam, appURI, fam)
}

func rsaKey() (crypto.Signer, error) { return rsa.GenerateKey(rand.Reader, 2048) }

func newKey(family string) (crypto.Signer, error) {
	switch family {
	case "nistP256":
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "nistP384":
		return ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case "brainpoolP256r1":
		return ecdsa.GenerateKey(brainpool.P256r1(), rand.Reader)
	case "brainpoolP384r1":
		return ecdsa.GenerateKey(brainpool.P384r1(), rand.Reader)
	case "curve25519":
		_, k, err := ed25519.GenerateKey(rand.Reader)
		return k, err
	case "curve448":
		_, k, err := ed448.GenerateKey(rand.Reader)
		return k, err
	}
	return nil, fmt.Errorf("no key family %q", family)
}

// eccCertificate is like ApplicationCertificate for an ECC key family (self-signed, ten years, the application URI
// and this host's names), kept as <dir>/<name>.der and a PKCS#8 <dir>/<name>.key.
func eccCertificate(dir, name, uri, family string) ([]byte, crypto.Signer, error) {
	appCertsMu.Lock()
	defer appCertsMu.Unlock()
	cacheKey := dir + "\x00" + name
	if c, ok := eccCerts[cacheKey]; ok {
		return c.der, c.key, nil
	}
	crtPath, keyPath := filepath.Join(dir, name+".der"), filepath.Join(dir, name+".key")
	if dir != "" {
		if der, err := os.ReadFile(crtPath); err == nil {
			if kb, err := os.ReadFile(keyPath); err == nil {
				if key, err := uapolicy.ParsePrivateKey(kb); err == nil && uapolicy.KeyMatchesCertificate(key, der) {
					eccCerts[cacheKey] = eccCert{der, key}
					return der, key, nil
				}
			}
		}
	}
	key, err := newKey(family)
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
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{u},
		DNSNames:              []string{host, "localhost"},
		BasicConstraintsValid: true,
	}
	der, err := uapolicy.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, nil, err
	}
	if dir != "" {
		if kb, err := uapolicy.MarshalPrivateKey(key); err == nil && os.MkdirAll(dir, 0o700) == nil {
			_ = os.WriteFile(crtPath, der, 0o644)
			_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600)
		}
	}
	eccCerts[cacheKey] = eccCert{der, key}
	return der, key, nil
}

type eccCert struct {
	der []byte
	key crypto.Signer
}

var eccCerts = map[string]eccCert{}

// userKey reads a user certificate's private key: RSA, ECDSA (NIST or Brainpool), Ed25519 or Ed448, PEM or DER.
func userKey(s string) (crypto.Signer, error) {
	kd, err := pemDER(s, "user key")
	if err != nil {
		return nil, err
	}
	k, err := uapolicy.ParsePrivateKey(kd)
	if err != nil {
		if rk, rerr := parseRSAKey(kd); rerr == nil {
			return rk, nil
		}
		return nil, errors.New("the user key is not a private key OPC UA takes (RSA, ECDSA, Ed25519 or Ed448)")
	}
	return k, nil
}
