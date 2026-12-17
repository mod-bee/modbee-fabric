// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses each connection type accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "iec-61850", func(a string) error {
		_, err := parse(a)
		return err
	})
	addresscases.Check(t, "iec-61850-goose", func(a string) error {
		_, err := parseStreamPoint(a, gooseForm, gooseAddressFor)
		return err
	})
	addresscases.Check(t, "iec-61850-sv", func(a string) error {
		_, err := parseSV(a)
		return err
	})
}
