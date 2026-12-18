// SPDX-License-Identifier: AGPL-3.0-only

package bacnetport

import (
	"strings"
	"testing"
)

func TestOneHolderAPort(t *testing.T) {
	release, err := Hold(47900, "the BACnet server")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Hold(47900, "a BACnet connection"); err == nil || !strings.Contains(err.Error(), "the BACnet server") {
		t.Fatalf("a second holder: %v", err)
	}
	other, err := Hold(47901, "a BACnet connection")
	if err != nil {
		t.Fatalf("another port: %v", err)
	}
	other()
	release()
	release() // twice: no effect
	again, err := Hold(47900, "a BACnet connection")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	again()
}
