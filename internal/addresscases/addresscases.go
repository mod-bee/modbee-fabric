// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package addresscases loads the address cases every field protocol's check must agree on (address-cases.json here,
// the same file as the platform's packages/edge-contract/test/address-cases.json, which the platform checks): the
// gateway's catalog runs them in TypeScript, each driver's own Validate in Go, so the two cannot drift apart.
package addresscases

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Cases are the addresses one protocol must accept and must refuse.
type Cases struct {
	Accept []string `json:"accept"`
	Refuse []string `json:"refuse"`
}

// For loads one protocol's cases (failing the test when they are missing).
func For(t *testing.T, protocol string) Cases {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	file := filepath.Join(filepath.Dir(here), "address-cases.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("address cases: %v", err)
	}
	all := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatalf("address cases: %v", err)
	}
	var c Cases
	if err := json.Unmarshal(all[protocol], &c); err != nil || len(c.Accept) == 0 || len(c.Refuse) == 0 {
		t.Fatalf("no address cases for %s", protocol)
	}
	return c
}

// Check runs the cases through a protocol's check: every accept passes, every refuse fails.
func Check(t *testing.T, protocol string, check func(address string) error) {
	t.Helper()
	c := For(t, protocol)
	for _, a := range c.Accept {
		if err := check(a); err != nil {
			t.Errorf("%s: %q refused but valid: %v", protocol, a, err)
		}
	}
	for _, a := range c.Refuse {
		if check(a) == nil {
			t.Errorf("%s: %q accepted but invalid", protocol, a)
		}
	}
}
