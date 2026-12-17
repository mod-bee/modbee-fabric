// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package rig finds the platform's test rig (modbee-iot-platform/edge/rig): its simulators and the third-party files
// this repository does not carry (p-net's GSDML). MODBEE_RIG names the folder; otherwise a checkout of
// modbee-iot-platform beside this one is used. A test that needs it skips, saying so, when there is none.
package rig

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Dir is the rig's folder, or "" when there is none.
func Dir() string {
	if d := os.Getenv("MODBEE_RIG"); d != "" {
		return d
	}
	_, here, _, _ := runtime.Caller(0)
	d := filepath.Join(filepath.Dir(here), "..", "..", "..", "modbee-iot-platform", "edge", "rig")
	if st, err := os.Stat(d); err == nil && st.IsDir() {
		return d
	}
	return ""
}

// File is a file of the rig (a path below its folder); the test skips when the rig or the file is not there.
func File(t testing.TB, rel string) string {
	t.Helper()
	d := Dir()
	if d == "" {
		t.Skipf("no test rig: set MODBEE_RIG to modbee-iot-platform/edge/rig (needed: %s)", rel)
	}
	f := filepath.Join(d, filepath.FromSlash(rel))
	if _, err := os.Stat(f); err != nil {
		t.Skipf("the test rig has no %s: %v", rel, err)
	}
	return f
}
