// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A double point read as a bool is on or off at its ends only: between them (0) and bad (3) it has no value, though
// the server calls it good.
func TestADoublePointIsOnOrOffAtItsEndsOnly(t *testing.T) {
	for code, want := range map[position]any{1: false, 2: true, 0: nil, 3: nil} {
		v := pointValue(&pb.Item{WireType: pb.WireType_BOOL}, code, drv.QualityGood, time.UnixMilli(5))
		if want == nil {
			if v.GetV() != nil || v.GetQuality() != drv.QualityBad {
				t.Errorf("position %d read as %v, want no value, bad", code, v)
			}
		} else if b, ok := v.GetV().(*pb.Value_B); !ok || b.B != want || v.GetQuality() != drv.QualityGood {
			t.Errorf("position %d read as %v, want a good %v", code, v, want)
		}
		if n := pointValue(&pb.Item{WireType: pb.WireType_UINT8}, code, drv.QualityGood, time.UnixMilli(5)); n.GetU() != uint64(code) || n.GetQuality() != drv.QualityGood {
			t.Errorf("position %d read as a number: %v", code, n)
		}
	}
}
