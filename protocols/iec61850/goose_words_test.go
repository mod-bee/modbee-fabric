// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import "testing"

// A subscriber's test result counts what it heard in words.
func TestCountedInWords(t *testing.T) {
	if got := counted(1, "control block", "control blocks"); got != "1 control block" {
		t.Error(got)
	}
	if got := counted(3, "stream", "streams"); got != "3 streams" {
		t.Error(got)
	}
}
