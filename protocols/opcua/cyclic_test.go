// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"testing"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// The values come with their frame or message: the host sends each report on at once (drv.Cyclic), not gathered
// for 20 ms.
func TestReportsAreCyclic(t *testing.T) {
	var c any = &pubsubConn{}
	if cy, ok := c.(drv.Cyclic); !ok || !cy.Cyclic() {
		t.Fatal("not drv.Cyclic")
	}
}
