// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"math"
	"testing"
)

// A value handed over in-process is any of Go's numbers, not only JSON's float64.
func TestNumberTakesGoNumbers(t *testing.T) {
	for _, c := range []struct {
		v    any
		want float64
		ok   bool
	}{
		{float64(2.5), 2.5, true}, {float32(1.5), 1.5, true}, {int64(-40000), -40000, true}, {uint64(7), 7, true},
		{int(3), 3, true}, {int32(-2), -2, true}, {uint32(9), 9, true}, {true, 1, true}, {"12", 12, true},
		{math.NaN(), 0, false}, {[]byte{1}, 0, false},
	} {
		got, ok := number(c.v)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("number(%#v) = %v, %v; want %v, %v", c.v, got, ok, c.want, c.ok)
		}
	}
}
