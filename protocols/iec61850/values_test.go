// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"testing"

	"github.com/otfabric/go-mms"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A double point read into a bool: on is true, off false; intermediate or bad is no value. As a number it is the code.
func TestDoublePointRead(t *testing.T) {
	for _, c := range []struct {
		bits string
		code uint64
		on   any // nil: refused
	}{{"00", 0, nil}, {"01", 1, false}, {"10", 2, true}, {"11", 3, nil}} {
		b := byte(0)
		if c.bits[0] == '1' {
			b |= 0x80
		}
		if c.bits[1] == '1' {
			b |= 0x40
		}
		v := goValue(mms.NewBitStringWithLength([]byte{b}, 2), nil, "stVal")
		got, err := asWire(v, pb.WireType_BOOL)
		if c.on == nil {
			if err == nil {
				t.Errorf("%s as bool: %v, want refused", c.bits, got)
			}
		} else if err != nil || got != c.on {
			t.Errorf("%s as bool: %v %v, want %v", c.bits, got, err, c.on)
		}
		n, err := asWire(v, pb.WireType_UINT8)
		if err != nil || n != c.code {
			t.Errorf("%s as a number: %v %v, want %d", c.bits, n, err, c.code)
		}
	}
}

// A bool written to a double point: true is on (10), false off (01); a number is the code, and one too big refused.
func TestDoublePointWrite(t *testing.T) {
	ts := &mms.TypeSpec{Type: mms.ValueTypeBitString, Size: 2}
	for _, c := range []struct {
		v    any
		want uint64
	}{{true, 2}, {false, 1}, {int64(0), 0}, {int64(3), 3}} {
		m, err := mmsValue(c.v, ts)
		if err != nil {
			t.Fatalf("%v: %v", c.v, err)
		}
		b, _ := m.BitString()
		if got := bitsValue(b, 2); got != c.want {
			t.Errorf("%v wrote %d, want %d", c.v, got, c.want)
		}
	}
	for _, v := range []any{int64(4), int64(-1), 1.5} {
		if _, err := mmsValue(v, ts); err == nil {
			t.Errorf("%v into 2 bits: no error", v)
		}
	}
}
