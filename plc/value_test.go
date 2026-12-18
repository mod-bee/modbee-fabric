// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import "testing"

// A string longer than its STRING is cut to it, its first bytes kept as the program's assignment keeps them; UTF-8 text
// is cut before a character, not in it; a STRING of no length takes it all.
func TestEncodeCutsAStringToItsLength(t *testing.T) {
	for _, c := range []struct {
		in     any
		length int
		want   string
	}{
		{"pump 7 hot", 80, "pump 7 hot"},
		{"pump 7 hot", 6, "pump 7"},
		{"pump 7 hot", 10, "pump 7 hot"},
		{"pump 7 hot", 0, "pump 7 hot"},
		{"Tür offen", 2, "T"}, // ü is 2 bytes: not split
		{"Tür offen", 3, "Tü"},
		{[]byte{'a', 'b', 0xff, 'c'}, 3, "ab\xff"}, // not UTF-8: bytes, as the runtime cuts
		{12345, 3, "123"},
	} {
		b, err := Encode(STR, c.length, c.in)
		if err != nil {
			t.Fatalf("%v in STRING(%d): %v", c.in, c.length, err)
		}
		if string(b) != c.want {
			t.Fatalf("%v in STRING(%d): %q, want %q", c.in, c.length, b, c.want)
		}
	}
}
