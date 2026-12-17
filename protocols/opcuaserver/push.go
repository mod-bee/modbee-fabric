// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // a certificate's thumbprint is its SHA-1 (OPC UA Part 4)
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
)

// With Config.Push a GDS manages the server's certificates by the push model of OPC UA Part 12: a session of a
// gateway administrator (SecurityAdmin) on a signed and encrypted channel changes the trust list and the application
// certificate through the ServerConfiguration object, and what ApplyChanges applies is kept in the PKI folder, where
// core shows it. The folder stays the trust list: a certificate core trusts or removes there is taken on the next
// settings round.

// applicationGroup is the certificate group of the application certificate and of the clients' trust list.
const applicationGroup = "DefaultApplicationGroup"

// trustFolders are the folders of the four lists of a trust list, in the order of trustLists.
var trustFolders = [4]struct {
	dir string
	crl bool
}{{"trusted/certs", false}, {"trusted/crl", true}, {"issuers/certs", false}, {"issuers/crl", true}}

func trustLists(tl *ua.TrustListDataType) [4]*[][]byte {
	return [4]*[][]byte{&tl.TrustedCertificates, &tl.TrustedCrls, &tl.IssuerCertificates, &tl.IssuerCrls}
}

func pkiFile(name string) bool {
	return strings.HasSuffix(name, ".der") || strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".crl")
}

// trustList is the trust list the PKI folder holds.
func (t *trustStore) trustList() *ua.TrustListDataType {
	t.mu.Lock()
	defer t.mu.Unlock()
	tl := &ua.TrustListDataType{SpecifiedLists: uint32(ua.TrustListMasksAll)}
	for i, l := range trustLists(tl) {
		*l = certificatesIn(filepath.Join(t.pki, filepath.FromSlash(trustFolders[i].dir)))
	}
	return tl
}

// storeTrustList makes the PKI folder hold tl: each certificate and revocation list in its folder, by its name and
// thumbprint, and nothing else there.
func (t *trustStore) storeTrustList(tl *ua.TrustListDataType) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, l := range trustLists(tl) {
		dir := filepath.Join(t.pki, filepath.FromSlash(trustFolders[i].dir))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		keep := map[string]bool{}
		for _, der := range *l {
			name := pkiName(der, trustFolders[i].crl)
			keep[name] = true
			if err := writeFile(filepath.Join(dir, name), der, 0o600); err != nil {
				return err
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() && !keep[e.Name()] && pkiFile(strings.ToLower(e.Name())) {
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// pkiName is the file name of a certificate or revocation list: its subject (a list: its issuer) and thumbprint.
func pkiName(der []byte, crl bool) string {
	if !crl {
		if c, err := x509.ParseCertificate(der); err == nil {
			name, _ := certificateName(c)
			return name
		}
	}
	sum := sha1.Sum(der) //nolint:gosec // see the import
	thumb := strings.ToUpper(hex.EncodeToString(sum[:]))
	who := "crl"
	if l, err := x509.ParseRevocationList(der); err == nil && l.Issuer.CommonName != "" {
		who = strings.TrimSpace(unsafeName.ReplaceAllString(l.Issuer.CommonName, "_"))
	}
	ext := ".der"
	if crl {
		ext = ".crl"
	}
	return who + " (" + thumb + ")" + ext
}

// writeFile writes a file whole: to a temporary file in its folder, then renamed over it.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// sameTrustList is whether a and b hold the same certificates and revocation lists, in any order.
func sameTrustList(a, b *ua.TrustListDataType) bool {
	if a == nil || b == nil {
		return a == b
	}
	la, lb := trustLists(a), trustLists(b)
	for i := range la {
		x, y := slices.Clone(*la[i]), slices.Clone(*lb[i])
		if len(x) != len(y) {
			return false
		}
		slices.SortFunc(x, bytes.Compare)
		slices.SortFunc(y, bytes.Compare)
		for j := range x {
			if !bytes.Equal(x[j], y[j]) {
				return false
			}
		}
	}
	return true
}

// pkiStore keeps what a GDS applies in the PKI folder: server.CertificateStore.
type pkiStore struct{ s *Server }

func (p pkiStore) StoreTrustList(_ context.Context, tl *ua.TrustListDataType) error {
	if sameTrustList(tl, p.s.trust.trustList()) {
		// The folder's own list, which the server took from it.
		return nil
	}
	if err := p.s.trust.storeTrustList(tl); err != nil {
		return err
	}
	p.s.cfg.Logf("a GDS changed the trust list: %d trusted certificates, %d issuer certificates, %d revocation lists",
		len(tl.TrustedCertificates), len(tl.IssuerCertificates), len(tl.TrustedCrls)+len(tl.IssuerCrls))
	return nil
}

func (p pkiStore) StoreCertificate(_ context.Context, _ *ua.NodeID, cert []byte, _ [][]byte, key crypto.Signer) error {
	c, err := x509.ParseCertificate(cert)
	if err != nil {
		return err
	}
	own := filepath.Join(p.s.cfg.PKI, "own")
	if err := os.MkdirAll(own, 0o700); err != nil {
		return err
	}
	if key != nil {
		rk, ok := key.(*rsa.PrivateKey)
		if !ok {
			return errors.New("the server's application certificate has an RSA key")
		}
		if err := writeFile(filepath.Join(own, "server.key"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rk)}), 0o600); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(own, "server.der"), cert, 0o644); err != nil {
		return err
	}
	_, thumb := certificateName(c)
	p.s.cfg.Logf("a GDS installed the application certificate %s (%s…)", c.Subject.CommonName, thumb[:16])
	return nil
}

// syncTrustList gives the server the trust list of the PKI folder when core changed it (an administrator trusted or
// removed a client's certificate).
func (s *Server) syncTrustList(ctx context.Context) error {
	if !s.cfg.Push {
		return nil
	}
	tl := s.trust.trustList()
	if sameTrustList(tl, s.srv.TrustList()) {
		return nil
	}
	return s.srv.SetGroupTrustList(ctx, s.srv.CertificateGroupID(applicationGroup), tl)
}

// OnRejected files the certificate of a client the trust list does not trust (nor its issuer), for an administrator
// to trust.
func (o *observer) OnRejected(r server.Rejection) {
	untrusted := r.Status == ua.StatusBadCertificateUntrusted || r.Status == ua.StatusBadCertificateChainIncomplete
	if o.s.cfg.Push && r.Service == server.RejectedOpenSecureChannel && untrusted && len(r.ClientCertificate) > 0 {
		o.s.trust.fileRejected(r.ClientCertificate)
	}
}
