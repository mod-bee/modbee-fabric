// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "ethernet-ip", func(a string) error {
		it := &pb.Item{Address: a, WireType: pb.WireType_INT32, BitIndex: -1}
		if strings.EqualFold(a, "@program") {
			it.WireType = pb.WireType_STRING // a text, never a number
		}
		_, err := Protocol{}.Validate(it)
		return err
	})
}
