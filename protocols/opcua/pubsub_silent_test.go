// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"fmt"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// One of two publishers falls silent: the one reader that hears both stays up, so the link does; the silent one's
// field keeps its last value as the last known, and the other's goes on good.
func TestASilentPublishersFieldsAreTheLastKnown(t *testing.T) {
	url := fmt.Sprintf("opc.udp://127.0.0.1:%d", freeUDPPort(t))
	publish(t, url, nil) // publisher 100, group 7, writer 3
	stop := publishFor(t, url)
	c, err := NewPubSub("").Dial(context.Background(), `{"address":"`+url+`","messageReceiveTimeoutMs":500}`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	items := []*pb.Item{{ItemId: 1, Address: "100/7/3/#0"}, {ItemId: 2, Address: "5/1/1/#0"}}
	got := subscribeFields(t, c, items...)
	waitFor(t, got, func(v *pb.Value) bool { return v.GetItemId() == 2 && v.GetQuality() == drv.QualityGood })
	stop()
	stopped := time.Now()
	var v *pb.Value
	for deadline := time.After(3 * time.Second); v == nil; {
		select {
		case x := <-got:
			if x.GetItemId() == 2 && x.GetQuality() != drv.QualityGood {
				v = x
			}
		case <-deadline:
			t.Fatal("the silent publisher's field was not reported")
		}
	}
	if v.GetQuality() != drv.QualityLastKnown {
		t.Fatalf("the silent publisher's field: %v", v)
	}
	if took := time.Since(stopped); took > 1500*time.Millisecond {
		t.Errorf("noticed after %v", took)
	}
	vals, _ := c.Read(context.Background(), items)
	if vals[0].GetQuality() != drv.QualityGood || vals[1].GetQuality() != drv.QualityLastKnown {
		t.Fatalf("read %v", vals)
	}
	select {
	case err := <-c.(drv.Watcher).Failed():
		t.Fatalf("the link failed with a publisher still heard: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
}
