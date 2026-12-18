// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"encoding/json"
	"testing"

	"github.com/mod-bee/modbee-fabric/plc"
)

// The outstation supports unsolicited reporting unless told not to, and reports a class only once the master enables
// it (IEEE 1815-2012 5.1.1.1.1 Rule 3): none from the start.
func TestTheOutstationsUnsolicitedReports(t *testing.T) {
	for settings, want := range map[string]bool{`{}`: true, `{"unsolicited":true}`: true, `{"unsolicited":false}`: false} {
		n := &plc.Node{ID: "o", Type: "dnp3-outstation", Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{}}
		_, cfg, _, _, err := dnp3Config(n)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Unsolicited.Enabled != want || len(cfg.Unsolicited.Classes) != 0 {
			t.Errorf("%s: unsolicited %+v, want enabled %t and no class before the master enables it", settings, cfg.Unsolicited, want)
		}
	}
}
