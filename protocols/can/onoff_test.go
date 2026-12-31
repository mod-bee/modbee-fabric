// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"bytes"
	"testing"
)

// Core sends an on/off tag's live value as 1 or 0.
func TestAServedBitTakesOneAndZero(t *testing.T) {
	s, err := Serve("0x123:1", "bool", 3, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[any]byte{1.0: 0xFF, 0.0: 0xF7, true: 0xFF, false: 0xF7} {
		if b, err := s.Lay([]byte{0, 0xF7}, v); err != nil || !bytes.Equal(b, []byte{0, want}) {
			t.Errorf("%v: % X, %v", v, b, err)
		}
	}
}
