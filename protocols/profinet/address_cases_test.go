// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses the connection type accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "profinet", func(a string) error {
		_, err := parse(a)
		return err
	})
}
