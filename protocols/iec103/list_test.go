package iec103

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A subscription asks for the list of recorded disturbances once and then passes on the lists the relay sends by
// itself (a new disturbance, IEC 60870-5-103 7.4.7), instead of asking every period.
func TestTheListOfDisturbancesIsAskedOnceAndFollowed(t *testing.T) {
	r := startRelay(t)
	c := dial(t, r, nil)
	var mu sync.Mutex
	var got []string
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "160/disturbances", pb.WireType_JSON)}, 1000, func(v []*pb.Value) {
		mu.Lock()
		for _, x := range v {
			got = append(got, x.GetJson())
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	// The answer to the request, and the list the relay sends after the general interrogation at the start.
	time.Sleep(1200 * time.Millisecond)
	before := r.lists.Load()
	time.Sleep(2500 * time.Millisecond)
	if n := r.lists.Load(); before == 0 || n != before {
		t.Errorf("%d lists in the first 1.2 s, %d more in the next 2.5 s with a period of 1 s, want none more", before, n-before)
	}
	r.second.Store(1)
	if err := r.server().SendDisturbanceList(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		last := ""
		if n > 0 {
			last = got[n-1]
		}
		mu.Unlock()
		if strings.Contains(last, `"fault":8`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay's own list was not passed on: %d values, last %s", n, last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
