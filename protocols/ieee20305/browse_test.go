// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestBrowseOffersEveryPointAsAnAddressTheDriverReads(t *testing.T) {
	queue, seen, leaves := []string{""}, map[string]bool{}, 0
	for len(queue) > 0 {
		from := queue[0]
		queue = queue[1:]
		for _, n := range browseLevel(from) {
			if seen[n.Address] {
				t.Fatalf("%s listed twice", n.Address)
			}
			seen[n.Address] = true
			if n.HasChildren {
				queue = append(queue, n.Address)
				continue
			}
			leaves++
			if _, err := parse(n.Address); err != nil {
				t.Fatalf("browsed %s does not parse: %v", n.Address, err)
			}
			if n.WireType == pb.WireType_WIRE_UNSPECIFIED {
				t.Fatalf("%s has no wire type", n.Address)
			}
		}
	}
	if leaves < 50 {
		t.Fatalf("only %d points", leaves)
	}
	for addr, want := range map[string]pb.WireType{
		"der/opModExpLimW": pb.WireType_FLOAT64, "der/active": pb.WireType_BOOL, "device/sfdi": pb.WireType_STRING, "mirror/power": pb.WireType_FLOAT64,
	} {
		found := false
		for _, f := range []string{"der", "device", "mirror"} {
			for _, n := range browseLevel(f) {
				if n.Address == addr {
					found = true
					if n.WireType != want {
						t.Errorf("%s reads as %v, want %v", addr, n.WireType, want)
					}
				}
			}
		}
		if !found {
			t.Errorf("%s not browsed", addr)
		}
	}
	for _, n := range browseLevel("der/settings") {
		if !n.Writable {
			t.Fatalf("a DER setting is written by the device: %s", n.Address)
		}
	}
}
