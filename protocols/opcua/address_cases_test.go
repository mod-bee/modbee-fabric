// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "opc-ua", func(a string) error {
		_, err := New("").Validate(&pb.Item{Address: a, WireType: pb.WireType_FLOAT64})
		return err
	})
}

func TestPubSubAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "opc-ua-pubsub", func(a string) error {
		_, err := NewPubSub("").Validate(&pb.Item{Address: a, WireType: pb.WireType_FLOAT64})
		return err
	})
}
