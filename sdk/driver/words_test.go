// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestWordsCarryTheirMessageValuesAndEnglish(t *testing.T) {
	w := Say("Assembly {n}, {size} octets", "n", 100, "size", 32)
	if w.Text() != "Assembly 100, 32 octets" || w.Values["n"] != "100" {
		t.Fatalf("%+v %q", w, w.Text())
	}
	n := Described(&pb.BrowseNode{Address: "@4/100/3"}, w)
	if n.Description != "Assembly 100, 32 octets" || n.DescriptionKey != "Assembly {n}, {size} octets" || n.DescriptionValues["size"] != "32" {
		t.Fatalf("%+v", n)
	}
	d := Found(&pb.DiscoveredDevice{Name: "x", Via: "kept"}, Say("CAN interface, up"), Words{})
	if d.Description != "CAN interface, up" || d.DescriptionKey != "CAN interface, up" || d.Via != "kept" || d.ViaKey != "" {
		t.Fatalf("%+v", d)
	}
	if d.Name != "x" || d.NameKey != "" {
		t.Fatalf("a device's own name has no message: %+v", d)
	}
	named := Named(&pb.DiscoveredDevice{}, Say("S7 CPU at {address}", "address", "10.0.0.5"))
	if named.Name != "S7 CPU at 10.0.0.5" || named.NameKey != "S7 CPU at {address}" || named.NameValues["address"] != "10.0.0.5" {
		t.Fatalf("%+v", named)
	}
}
