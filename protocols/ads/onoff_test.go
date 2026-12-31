// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import "testing"

// Core sends an on/off tag's live value as 1 or 0.
func TestABoolTakesOneAndZero(t *testing.T) {
	for v, want := range map[any]byte{1.0: 1, 0.0: 0, true: 1, false: 0} {
		if b, err := Encode("BOOL", v); err != nil || len(b) != 1 || b[0] != want {
			t.Errorf("%v: % X, %v", v, b, err)
		}
	}
}
