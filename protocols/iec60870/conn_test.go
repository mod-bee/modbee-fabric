// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestTheStationsQualityFlagsTravelWithEachValue(t *testing.T) {
	c := NewConn(App{}, Options{})
	c.OnASDU(&asdu.ASDU{CommonAddr: 47, Objects: []asdu.InformationObject{
		asdu.MeasuredFloat{IOA: 11, Value: 20.5},
		asdu.MeasuredFloat{IOA: 12, Value: 99, Quality: asdu.QualityInvalid},
		asdu.MeasuredFloat{IOA: 13, Value: 1, Quality: asdu.QualityNotTopical},
		asdu.MeasuredFloat{IOA: 14, Value: 2, Quality: asdu.QualitySubstituted},
		asdu.SinglePoint{IOA: 15, Value: true, Quality: asdu.QualityBlocked},
		asdu.IntegratedTotal{IOA: 16, Value: 7, Carry: true},
		asdu.ProtectionEvent{IOA: 17, State: asdu.DoubleOn, Quality: asdu.QualityElapsedInvalid},
	}})
	want := map[string]uint32{"47/11": drv.QualityGood, "47/12": drv.QualityBad, "47/13": drv.QualityStale, "47/14": drv.QualityLastKnown,
		"47/15": drv.QualityBad, "47/16": drv.QualityLastKnown, "47/17": drv.QualityLastKnown}
	for k, q := range want {
		if r, ok := c.Last(k); !ok || r.Quality != q {
			t.Errorf("%s: quality %d (reported %v), want %d", k, r.Quality, ok, q)
		}
	}
	// Information object 0 is the station's own (a command's confirmation), never a point.
	c.OnASDU(&asdu.ASDU{CommonAddr: 47, Objects: []asdu.InformationObject{asdu.SinglePoint{IOA: 0, Value: true}}})
	if _, ok := c.Last("47/0"); ok {
		t.Fatal("information object 0 was kept as a point")
	}
}

func TestADoublePointIsOnOnlyAtTwo(t *testing.T) {
	it := &pb.Item{ItemId: 7, WireType: pb.WireType_BOOL}
	for code, want := range map[int64]bool{1: false, 2: true} {
		v := ValueOf(it, Report{Value: code, Coded: true, Quality: drv.QualityLastKnown, At: 5})
		if b, ok := v.GetV().(*pb.Value_B); !ok || b.B != want || v.GetQuality() != drv.QualityLastKnown {
			t.Errorf("double point %d read as %v", code, v)
		}
	}
	// Between its ends (0) and faulty (3) it is neither: no value, and never a good one.
	for _, code := range []int64{0, 3} {
		for from, want := range map[uint32]uint32{drv.QualityGood: drv.QualityBad, drv.QualityStale: drv.QualityStale} {
			if v := ValueOf(it, Report{Value: code, Coded: true, Quality: from, At: 5}); v.GetV() != nil || v.GetQuality() != want || v.GetSourceTsMs() != 5 {
				t.Errorf("double point %d read as %v, want no value with quality %d", code, v, want)
			}
		}
		if v := ValueOf(&pb.Item{WireType: pb.WireType_UINT8}, Report{Value: code, Coded: true, Quality: drv.QualityGood}); v.GetU() != uint64(code) || v.GetQuality() != drv.QualityGood {
			t.Errorf("double point %d read as a number: %v", code, v)
		}
	}
	if got := coerce(int64(2), pb.WireType_INT32, true); got != int64(2) {
		t.Errorf("a double point read as a number lost its code: %v", got)
	}
}

// Every monitored type the library decodes reads with its value, its quality and the station's time tag.

// A scan's addresses are parsed and checked once, by its plan: every read of the plan gives each item its value.
func TestAScanIsReadThroughItsPlan(t *testing.T) {
	c := NewConn(App{}, Options{Params: asdu.Params{CommonAddrSize: 2, IOASize: 2}})
	var _ drv.Planner = c
	c.OnASDU(&asdu.ASDU{CommonAddr: 47, Objects: []asdu.InformationObject{asdu.MeasuredFloat{IOA: 11, Value: 20.5}}})
	items := []*pb.Item{
		{ItemId: 1, Address: "47/11", WireType: pb.WireType_FLOAT64},
		{ItemId: 2, Address: "47/70000", WireType: pb.WireType_FLOAT64}, // beyond two-octet object addresses
		{ItemId: 3, Address: "not an address", WireType: pb.WireType_FLOAT64},
	}
	plan := c.Plan(items)
	for scan := 0; scan < 2; scan++ {
		out, err := plan.Read(context.Background())
		if err != nil || len(out) != 3 {
			t.Fatalf("scan %d: %d values, %v", scan, len(out), err)
		}
		if out[0].GetQuality() != drv.QualityGood || out[0].GetItemId() != 1 {
			t.Errorf("scan %d: the reported point read %v", scan, out[0])
		}
		for _, v := range out[1:] {
			if v.GetQuality() != drv.QualityBad {
				t.Errorf("scan %d: item %d read quality %d, want bad", scan, v.GetItemId(), v.GetQuality())
			}
		}
	}
}
