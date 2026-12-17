// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both). As json, which every point reads as but the
// clock points (a log's buffer reads only as json).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "bacnet", func(a string) error {
		_, err := Protocol{}.Validate(&pb.Item{Address: a, WireType: pb.WireType_JSON, BitIndex: -1})
		return err
	})
}
