package iec102

import (
	"context"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// asked records the start of each time range read.
func asked(t *testing.T) func() []time.Time {
	var mu sync.Mutex
	var froms []time.Time
	rangeAsked = func(_ uint8, from time.Time) {
		mu.Lock()
		froms = append(froms, from)
		mu.Unlock()
	}
	t.Cleanup(func() { rangeAsked = nil })
	return func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), froms...)
	}
}

// After its first read a subscription asks the meter from the newest period it passed on, not the whole lookback
// again, and passes on no period twice.
func TestASubscriptionAsksFromTheNewestPeriod(t *testing.T) {
	froms := asked(t)
	m := startMeter(t, nil)
	c := dial(t, m, map[string]any{"refreshS": 0})
	var mu sync.Mutex
	var got []*pb.Value
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "11/1", pb.WireType_UINT32)}, 1000, func(v []*pb.Value) {
		mu.Lock()
		got = append(got, v...)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	deadline := time.Now().Add(5 * time.Second)
	for len(froms()) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("%d reads in 5 s", len(froms()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	f := froms()
	newest := time.Now().UTC().Truncate(time.Hour)
	if d := time.Since(f[0]); d < 3*time.Hour-time.Minute {
		t.Errorf("the first read starts %v ago, want the lookback (3 h)", d)
	}
	for i, from := range f[1:3] {
		if !from.Equal(newest) {
			t.Errorf("read %d starts at %v, want the newest period's end %v", i+2, from, newest)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Errorf("%d values passed on, want the 3 periods once each", len(got))
	}
}

// Within the refresh time the subscription asks the meter nothing more.
func TestASubscriptionKeepsToTheRefreshTime(t *testing.T) {
	froms := asked(t)
	m := startMeter(t, nil)
	c := dial(t, m, map[string]any{"refreshS": 60})
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "11/1", pb.WireType_UINT32)}, 1000, func([]*pb.Value) {})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	time.Sleep(2500 * time.Millisecond)
	if n := len(froms()); n != 1 {
		t.Errorf("%d reads in 2.5 s with a refresh time of 60 s, want 1", n)
	}
}
