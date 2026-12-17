// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	cases := []struct {
		w    pb.WireType
		in   any
		want any
	}{
		{pb.WireType_INT16, float64(-1234), int64(-1234)},
		{pb.WireType_UINT32, int64(4000000000), uint64(4000000000)},
		{pb.WireType_FLOAT32, 1.5, 1.5},
		{pb.WireType_FLOAT64, float64(-2.25), -2.25},
		{pb.WireType_BOOL, true, true},
		{pb.WireType_INT8, int64(-7), int64(-7)},
	}
	for _, c := range cases {
		b, err := EncodeBE(c.w, c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.w, err)
		}
		got, err := DecodeBE(c.w, b)
		if err != nil || got != c.want {
			t.Errorf("%s: %v → %v (%v)", c.w, c.in, got, err)
		}
	}
}

func TestValuesThatDoNotFitAreRefused(t *testing.T) {
	for _, c := range []struct {
		w pb.WireType
		v any
	}{{pb.WireType_INT16, float64(40000)}, {pb.WireType_UINT16, float64(-1)}, {pb.WireType_UINT8, int64(256)}, {pb.WireType_INT32, "x"}} {
		if _, err := EncodeBE(c.w, c.v); err == nil {
			t.Errorf("%s accepted %v", c.w, c.v)
		}
	}
}

func TestOnlyChangesAreChanges(t *testing.T) {
	a := ToValue(1, float64(2), 1)
	b := ToValue(1, float64(2), 2) // later, same value and quality
	if !SameValue(a, b) {
		t.Error("same value at a later time is not a change")
	}
	if SameValue(a, ToValue(1, float64(3), 2)) {
		t.Error("a new value is a change")
	}
	if SameValue(a, Bad(1, QualityNotConnected, 2)) {
		t.Error("a new quality is a change")
	}
	if !SameValue(ToValue(1, []any{1.0, 2.0}, 1), ToValue(1, []any{1.0, 2.0}, 2)) {
		t.Error("an unchanged array")
	}
}

func TestSameValueByKindAndDecoded(t *testing.T) {
	j := func(s string) *pb.Value { return &pb.Value{V: &pb.Value_Json{Json: s}, Quality: QualityGood} }
	cases := []struct {
		a, b *pb.Value
		same bool
	}{
		{j(`{"a":1,"b":2}`), j(`{"b":2,"a":1}`), true},
		{j(`[1,2]`), j(`[1,3]`), false},
		{ToValue(1, int64(5), 0), ToValue(1, uint64(5), 0), false},
		{ToValue(1, []byte{1, 2}, 0), ToValue(1, []byte{1, 2}, 0), true},
		{ToValue(1, "on", 0), ToValue(1, "off", 0), false},
	}
	for i, c := range cases {
		if SameValue(c.a, c.b) != c.same {
			t.Errorf("case %d: SameValue is %v", i, !c.same)
		}
	}
}
