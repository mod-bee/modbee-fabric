// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAControlMessageStartsOnlyTheClassesItChanges(t *testing.T) {
	s := newSubscription(nil, "c", nil)
	var mu sync.Mutex
	var started []string
	stopped := map[string]int{}
	s.start = func(ctx context.Context, class string, _ uint32) {
		mu.Lock()
		started = append(started, class)
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		stopped[class]++
		mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	classes := func(fast, slow uint32) []*pb.ScanClass {
		return []*pb.ScanClass{{Name: "fast", PeriodMs: fast}, {Name: "slow", PeriodMs: slow}}
	}
	item := func(id uint32, class string) *pb.SubscriptionCtl_Assign {
		return &pb.SubscriptionCtl_Assign{Item: &pb.Item{ItemId: id}, ScanClass: class}
	}
	check := func(ctl *pb.SubscriptionCtl, want ...string) {
		t.Helper()
		mu.Lock()
		started = nil
		mu.Unlock()
		s.apply(ctx, ctl)
		got := waitStarted(&mu, &started, len(want))
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("started %v, want %v", got, want)
		}
	}
	check(&pb.SubscriptionCtl{ScanClasses: classes(100, 1000), Add: []*pb.SubscriptionCtl_Assign{item(1, "fast"), item(2, "slow")}}, "fast", "slow")
	check(&pb.SubscriptionCtl{ScanClasses: classes(100, 1000), Add: []*pb.SubscriptionCtl_Assign{item(3, "fast")}}, "fast")
	check(&pb.SubscriptionCtl{ScanClasses: classes(100, 1000)})
	check(&pb.SubscriptionCtl{ScanClasses: classes(100, 5000)}, "slow")
	check(&pb.SubscriptionCtl{Remove: []uint32{2}}, "slow")
	check(&pb.SubscriptionCtl{Add: []*pb.SubscriptionCtl_Assign{item(1, "slow")}}, "fast", "slow") // an item moved between classes
	mu.Lock()
	defer mu.Unlock()
	if stopped["fast"] != 2 || stopped["slow"] != 3 {
		t.Fatalf("stopped %v", stopped)
	}
}

// waitStarted waits until n classes started (each runs on its own goroutine) and returns them.
func waitStarted(mu *sync.Mutex, started *[]string, n int) []string {
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := slices.Clone(*started)
		mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			time.Sleep(20 * time.Millisecond) // and none beyond them
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(*started)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReportsThatComeOneByOneGoTogether(t *testing.T) {
	var mu sync.Mutex
	var batches [][]*pb.Value
	g := newGatherer(func(v []*pb.Value) { mu.Lock(); batches = append(batches, v); mu.Unlock() }, 30*time.Millisecond)
	for i := range 50 {
		g.add([]*pb.Value{{ItemId: uint32(i)}})
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if len(batches) != 1 || len(batches[0]) != 50 {
		t.Fatalf("batches %d", len(batches))
	}
	batches = nil
	mu.Unlock()
	full := make([]*pb.Value, batchMax)
	g.add(full) // a full batch goes at once
	mu.Lock()
	if len(batches) != 1 {
		t.Fatalf("a full batch waited")
	}
	mu.Unlock()
	g.add([]*pb.Value{{ItemId: 1}})
	g.stop() // what is gathered goes
	g.add([]*pb.Value{{ItemId: 2}})
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 3 {
		t.Fatalf("batches after stop: %d", len(batches))
	}
}
