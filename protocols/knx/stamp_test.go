package knx

import (
	"context"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A telegram's value carries the time the library received it, not when the gateway handled it.
func TestATelegramsValueHasItsReceiveTime(t *testing.T) {
	b := newFakeBus(t, nil)
	c := testConn(t, b, Config{Host: "h"})
	it := &pb.Item{ItemId: 1, Address: "1/1/1:DPT_Value_2_Count", WireType: pb.WireType_INT16, BitIndex: -1, OptionsJson: `{"readAtStart":"no"}`}
	got := &collected{last: map[uint32]*pb.Value{}}
	stop, err := c.Subscribe(context.Background(), []*pb.Item{it}, 1000, got.send)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	at := time.Now().Add(-2 * time.Second).Truncate(time.Millisecond)
	b.fn(ga(t, "1/1/1"), bytesOf(t, "DPT_Value_2_Count", 9), at)
	deadline := time.Now().Add(2 * time.Second)
	for got.get(1).GetI() != 9 {
		if time.Now().After(deadline) {
			t.Fatalf("not reported: %v", got.get(1))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ts := got.get(1).GetSourceTsMs(); ts != at.UnixMilli() {
		t.Fatalf("source time %d, want the telegram's %d", ts, at.UnixMilli())
	}
}
