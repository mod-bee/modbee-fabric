// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A renewal the device refuses (here the object was deleted) leaves it sending nothing: the subscription's points are
// read instead, and say so, rather than keeping their last value as good.
func TestARefusedRenewalIsRead(t *testing.T) {
	for _, multiple := range []bool{true, false} {
		t.Run(map[bool]string{true: "one subscription", false: "per object"}[multiple], func(t *testing.T) {
			r := startRig(t)
			c := r.dial(t, `,"covLifetimeS":2`)
			c.noCOVMultiple.Store(!multiple)
			exists := pt("analog-value,7/@exists", pb.WireType_BOOL)
			if st := writeValue(t, c, exists, true); !st.Ok {
				t.Fatal(st.Error)
			}
			pv := pt("analog-value,7/present-value", pb.WireType_FLOAT32)
			var mu sync.Mutex
			var got []*pb.Value
			stop, err := c.Subscribe(ctxT(t), []*pb.Item{pv}, 200, func(vs []*pb.Value) {
				mu.Lock()
				got = append(got, vs...)
				mu.Unlock()
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			if st := writeValue(t, c, exists, false); !st.Ok {
				t.Fatal(st.Error)
			}
			deleted := time.Now()
			for {
				mu.Lock()
				last := got[len(got)-1]
				mu.Unlock()
				if last.GetQuality() != drv.QualityGood {
					t.Logf("reported %d %v after the delete", last.GetQuality(), time.Since(deleted).Round(time.Millisecond))
					break
				}
				if time.Since(deleted) > 4*time.Second {
					t.Fatalf("the deleted object's point is still good: %v", last)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Made again, it is renewed and its point good again.
			if st := writeValue(t, c, exists, true); !st.Ok {
				t.Fatal(st.Error)
			}
			made := time.Now()
			for {
				mu.Lock()
				last := got[len(got)-1]
				mu.Unlock()
				if last.GetQuality() == drv.QualityGood {
					return
				}
				if time.Since(made) > 4*time.Second {
					t.Fatalf("the object made again is not good: %v", last)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
