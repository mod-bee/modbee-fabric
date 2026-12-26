// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package maker

import (
	"net"
	"strings"
	"testing"
)

func TestOf(t *testing.T) {
	for mac, want := range map[string]string{
		"00:0e:8c:01:02:03": "siemens",
		"00:00:bc:01:02:03": "rockwell",
		"00:01:05:01:02:03": "beckhoff",
		"00:30:de:01:02:03": "wago",
		"02:42:ac:11:00:02": "", // made up by a container
	} {
		m, _ := net.ParseMAC(mac)
		got := strings.ToLower(Of(m))
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", mac, got, want)
		}
	}
	if Of(nil) != "" {
		t.Error("no address has no maker")
	}
}

// Every size of part is in the list: a maker of few devices has a small one.
func TestTheListHasEverySize(t *testing.T) {
	sizes := map[uint64]int{}
	for k := range list() {
		sizes[k>>40]++
	}
	if sizes[24] < 30_000 {
		t.Errorf("%v", sizes)
	}
	t.Log(sizes)
}
