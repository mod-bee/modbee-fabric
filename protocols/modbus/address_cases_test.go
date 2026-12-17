// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "modbus-tcp", func(a string) error {
		_, err := ParseAddress(a)
		return err
	})
	addresscases.Check(t, "modbus-rtu", func(a string) error {
		_, err := ParseAddress(a)
		return err
	})
}
