// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses this driver accepts, an OID or a trap point, are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "snmp", func(a string) error {
		if _, _, isTrap, err := trapAddress(a); isTrap {
			return err
		}
		_, err := oid(a)
		return err
	})
}
