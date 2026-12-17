// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"testing"

	"github.com/otfabric/go-serial"
)

// DTR/DSR flow control is a gateway's on every operating system.
func TestDTRDSROnEveryGateway(t *testing.T) {
	if flow, err := (Lines{FlowControl: "dtr-dsr"}).Check(); err != nil || flow != serial.FlowDTRDSR {
		t.Fatalf("%s, %v", flow, err)
	}
}
