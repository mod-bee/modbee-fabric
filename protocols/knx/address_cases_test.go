// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both).
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "knx", func(a string) error {
		_, err := pointOf(&pb.Item{Address: a, WireType: wireFor(a), BitIndex: -1})
		return err
	})
}

// wireFor is a wire type the address's datapoint type (or management point) reads as, so a case tests the address
// alone.
func wireFor(a string) pb.WireType {
	switch a = strings.TrimSpace(a); {
	case strings.HasSuffix(a, ":DESCRIPTOR"):
		return pb.WireType_UINT16
	case strings.Contains(a, "PROPERTY/") || strings.Contains(a, "FEATURE/"):
		return pb.WireType_BYTES
	case strings.HasSuffix(a, "DateTime"):
		return pb.WireType_DATETIME
	case strings.HasSuffix(a, "RGB"):
		return pb.WireType_JSON
	case strings.HasSuffix(a, "Switch"):
		return pb.WireType_BOOL
	case strings.HasSuffix(a, "8859_1"):
		return pb.WireType_STRING
	}
	return pb.WireType_FLOAT64
}
