// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "dnp3", func(a string) error {
		_, err := parse(a)
		return err
	})
}

// Every kind of point has a name a person reads when browsing.
func TestEveryKindHasAName(t *testing.T) {
	for long := range kinds {
		if kindNames[long] == "" {
			t.Errorf("%s has no name", long)
		}
	}
}
