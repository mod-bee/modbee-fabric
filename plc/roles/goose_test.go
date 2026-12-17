// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/iec61850"
)

// A GOOSE subscriber's interface it may not open (no CAP_NET_RAW here) or that does not exist: the reason the node's
// page shows names the controller's own remedy, never the gateway's.
func TestGOOSEInterfaceReason(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, iface := range []string{"lo", "nosuch0"} {
		_, err := iec61850.NewGOOSE().Dial(ctx, `{"transport":"ethernet","interface":"`+iface+`","silenceMs":100}`)
		if err == nil {
			t.Fatalf("%s: dialled", iface)
		}
		got := own(err.Error())
		t.Logf("%s: %s", iface, got)
		if strings.Contains(got, "gateway") {
			t.Errorf("%s: %q names the gateway", iface, got)
		}
		if strings.Contains(got, "CAP_NET_RAW") && !strings.Contains(got, rawEthernet) {
			t.Errorf("%s: %q: the driver's words for CAP_NET_RAW changed; ownWords no longer replaces them", iface, got)
		}
	}
	if _, err := iec61850.NewGOOSE().Dial(ctx, `{"transport":"ethernet"}`); err == nil || !strings.Contains(own(err.Error()), "ip link show") {
		t.Errorf("no interface: %v", err)
	}
}

func TestGOOSERoleRegistered(t *testing.T) {
	found := false
	for _, p := range builtIn("") {
		if p.Info().GetType() == "iec-61850-goose" {
			found = true
		}
	}
	if !found {
		t.Error("the GOOSE driver is not among the PLC's drivers")
	}
}
