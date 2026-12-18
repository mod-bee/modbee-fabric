package can

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A value carries the time the transport received its frame (the kernel's, on SocketCAN), not when the gateway got
// round to it.
func TestAValueHasItsFramesReceiveTime(t *testing.T) {
	stamp := time.Now().Add(-1500 * time.Millisecond).Truncate(time.Millisecond)
	c, _, device := onBusWith(t, nil, virtual.Config{Name: "gateway-can", Clock: func() time.Time { return stamp }})
	got := make(chan []*pb.Value, 4)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "0x123:0", pb.WireType_UINT8)}, 100, func(v []*pb.Value) { got <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f, err := canbus.NewStandard(0x123, []byte{7})
	send(t, device, f, err)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case v := <-got:
			if len(v) == 0 || v[0].GetU() != 7 {
				continue
			}
			if v[0].GetSourceTsMs() != stamp.UnixMilli() {
				t.Fatalf("source time %d, want the frame's receive time %d", v[0].GetSourceTsMs(), stamp.UnixMilli())
			}
			return
		case <-deadline:
			t.Fatal("no report")
		}
	}
}
