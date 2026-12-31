// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import "testing"

// Core sends an on/off tag's live value as 1 or 0.
func TestAServedSwitchTakesOneAndZero(t *testing.T) {
	s, err := Serve("1/2/3:DPT_Switch", "bool")
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[any]byte{1.0: 1, 0.0: 0, true: 1, false: 0} {
		if b, err := s.Encode(v); err != nil || len(b) != 1 || b[0] != want {
			t.Errorf("%v: % X, %v", v, b, err)
		}
	}
}
