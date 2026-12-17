// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/gds"
	"github.com/otfabric/go-opcua/ua"
)

// eventually retries f for a few seconds until it holds.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !f(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

func holds(list [][]byte, der []byte) bool {
	for _, c := range list {
		if bytes.Equal(c, der) {
			return true
		}
	}
	return false
}

func TestServer_PushCertificateManagement(t *testing.T) {
	r := newRigWith(t, true)
	r.core.mu.Lock()
	r.core.users["ada"] = "admin"
	r.core.mu.Unlock()
	ctx := context.Background()

	// A client the trust list does not hold is refused and filed for an administrator, who trusts it in core.
	if _, err := r.connect(t, "ada", "pw"); err == nil {
		t.Fatal("a client was let in before its certificate was trusted")
	}
	eventually(t, "the refused certificate is filed in rejected/", func() bool { return len(certificatesIn(filepath.Join(r.pki, "rejected"))) == 1 })
	r.trust(t)
	var admin *opcua.Client
	eventually(t, "the certificate core trusted is taken", func() bool {
		c, err := r.connect(t, "ada", "pw")
		admin = c
		return err == nil
	})

	g := gds.New(admin)
	tl, err := g.ReadTrustList(ctx, ua.TrustListMasksAll)
	if err != nil || !holds(tl.TrustedCertificates, r.cert) {
		t.Fatalf("the trust list a GDS reads is the folder's: %v %v", err, tl)
	}

	// A GDS trusts another client: kept in trusted/certs, where core shows it.
	other, _, err := opcuadrv.ApplicationCertificate(t.TempDir(), "other", "urn:test:other")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.AddCertificate(ctx, other, true); err != nil {
		t.Fatalf("an administrator adds a certificate: %v", err)
	}
	if err := g.ApplyChanges(ctx); err != nil && !errors.Is(err, ua.StatusBadNothingToDo) {
		t.Fatalf("ApplyChanges: %v", err)
	}
	eventually(t, "the added certificate is in trusted/certs", func() bool {
		return holds(certificatesIn(filepath.Join(r.pki, "trusted", "certs")), other)
	})

	// A viewer may not.
	viewer, err := r.connect(t, "val", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if err := gds.New(viewer).AddCertificate(ctx, other, true); !errors.Is(err, ua.StatusBadUserAccessDenied) {
		t.Fatalf("a viewer changed the trust list: %v", err)
	}

	// An administrator removes it in core: the server's trust list follows the folder.
	entries, _ := os.ReadDir(filepath.Join(r.pki, "trusted", "certs"))
	for _, e := range entries {
		if raw, _ := os.ReadFile(filepath.Join(r.pki, "trusted", "certs", e.Name())); bytes.Equal(raw, other) {
			if err := os.Remove(filepath.Join(r.pki, "trusted", "certs", e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	eventually(t, "the removed certificate leaves the server's trust list", func() bool {
		return !holds(r.srv.srv.TrustList().TrustedCertificates, other) && holds(r.srv.srv.TrustList().TrustedCertificates, r.cert)
	})
}
