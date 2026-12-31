// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canlink

import (
	"strings"
	"testing"
	"time"
)

func TestReceived(t *testing.T) {
	stamp := time.Now().Add(-300 * time.Millisecond).Round(0) // as the kernel gives it: without a monotonic reading
	at := Received(stamp)
	if d := at.Sub(stamp); d.Abs() > time.Millisecond {
		t.Errorf("the frame's own time moved by %v", d)
	}
	for what, stamp := range map[string]time.Time{"none": {}, "before the clock was set back": time.Now().Add(time.Hour).Round(0), "before it was set on": time.Now().Add(-time.Hour).Round(0)} {
		if age := time.Since(Received(stamp)); age < 0 || age > time.Second {
			t.Errorf("%s: %v old", what, age)
		}
	}
	if !strings.Contains(at.String(), "m=") {
		t.Error("its age would follow the machine's clock")
	}
}
