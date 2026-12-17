// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"slices"
	"testing"

	"github.com/mod-bee/modbee-fabric/plc"
)

// The IDE's iec61850-sv-subscriber protocol runs as a client role on the gateway's Sampled Values driver.
func TestSampledValuesRole(t *testing.T) {
	if !slices.Contains(plc.Protocols(), "iec61850-sv-subscriber") {
		t.Fatal("iec61850-sv-subscriber is not registered")
	}
	found := false
	for _, p := range builtIn("") {
		found = found || p.Info().GetType() == "iec-61850-sv"
	}
	if !found {
		t.Fatal("the Sampled Values driver is not built in")
	}
}
