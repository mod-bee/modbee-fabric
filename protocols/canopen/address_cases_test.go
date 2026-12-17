// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses this driver accepts are exactly the ones the catalog's first check accepts
// (packages/edge-contract/test/address-cases.json, run through both). The wire type is one each address's data can be
// read as, so only the address is under test.
func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "canopen", func(a string) error {
		w := pb.WireType_UINT32
		switch {
		case strings.Contains(a, "STRING"):
			w = pb.WireType_STRING
		case strings.Contains(a, "RECORD"):
			w = pb.WireType_BYTES
		case strings.Contains(a, "REAL"):
			w = pb.WireType_FLOAT64
		case strings.HasPrefix(a, "SDO:0:") || strings.HasPrefix(a, "SDO:1") && len(strings.SplitN(a, ":", 3)[1]) == 3 || strings.HasPrefix(a, "SDO:2") && len(strings.SplitN(a, ":", 3)[1]) == 3:
			w = pb.WireType_JSON
		case strings.Contains(a, "HEARTBEAT") || strings.Contains(a, "NMT") || strings.HasSuffix(a, ":CONFIG") || strings.HasPrefix(a, "NODE"):
			w = pb.WireType_JSON
		case strings.HasPrefix(a, "PROGRAM"):
			w = pb.WireType_BYTES
		case strings.HasSuffix(a, ":HALT"):
			w = pb.WireType_BOOL
		case strings.HasPrefix(a, "TIME") || strings.Contains(a, ":TIME_"):
			w = pb.WireType_INT64
		}
		_, err := tagOf(&pb.Item{Address: a, WireType: w, BitIndex: -1})
		return err
	})
}
