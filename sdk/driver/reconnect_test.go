// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestBackoffWaitsAreJitteredWithinADoublingCeiling(t *testing.T) {
	ceilings := []time.Duration{}
	b := backoff{base: time.Second, cap: 30 * time.Second, jitter: func(n time.Duration) time.Duration { ceilings = append(ceilings, n); return n }}
	for range 8 {
		b.next()
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		if ceilings[i] != w*time.Second {
			t.Fatalf("ceilings %v, want %v s", ceilings, want)
		}
	}
	b.reset()
	b.next()
	if ceilings[len(ceilings)-1] != time.Second {
		t.Fatalf("after a reset the ceiling is %v", ceilings[len(ceilings)-1])
	}

	r := backoff{base: time.Second, cap: 30 * time.Second, jitter: randN}
	low, high := false, false
	for range 2000 {
		c := r.ceiling()
		d := r.next()
		if d < 0 || d > c {
			t.Fatalf("wait %v outside [0, %v]", d, c)
		}
		if c == r.cap && d < c/4 {
			low = true
		}
		if c == r.cap && d > c*3/4 {
			high = true
		}
	}
	if !low || !high {
		t.Fatalf("waits not spread over [0, cap]: low %v high %v", low, high)
	}
}

func TestReconnectDefaults(t *testing.T) {
	r := Reconnect{BackoffBase: time.Minute}.withDefaults()
	if r.DialTimeout != DefaultDialTimeout || r.StableAfter != DefaultStableAfter || r.BackoffCap != time.Minute {
		t.Fatalf("%+v", r)
	}
	if r.MaxDials != max(MinDials, DialsPerCPU*runtime.NumCPU()) {
		t.Fatalf("dial slots %d", r.MaxDials)
	}
	if g := newDialGate(Reconnect{MaxDials: 3}); cap(g.slots) != 3 {
		t.Fatalf("slots %d", cap(g.slots))
	}
}

// dropping connections fail as soon as they are made: a device that accepts and hangs up.
type dropping struct{ failed chan error }

func (d *dropping) Identity(context.Context) (string, error) { return "", nil }
func (d *dropping) Read(context.Context, []*pb.Item) ([]*pb.Value, error) {
	return nil, nil
}
func (d *dropping) Write(context.Context, []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	return nil, nil
}
func (d *dropping) Close() error         { return nil }
func (d *dropping) Failed() <-chan error { return d.failed }

type droppingProto struct{ dials atomic.Int64 }

func (p *droppingProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "d"} }
func (p *droppingProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *droppingProto) Dial(context.Context, string) (Conn, error) {
	p.dials.Add(1)
	c := &dropping{failed: make(chan error, 1)}
	c.failed <- errors.New("hung up")
	return c, nil
}

// ceilingsOf runs a link to a device that hangs up at once, and returns the backoff ceilings of its first n waits.
func ceilingsOf(t *testing.T, stableAfter time.Duration, n int) []time.Duration {
	t.Helper()
	g := newDialGate(Reconnect{BackoffBase: time.Millisecond, BackoffCap: 64 * time.Millisecond, StableAfter: stableAfter})
	var mu sync.Mutex
	var seen []time.Duration
	g.jitter = func(c time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, c)
		return 0
	}
	l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "d"}, &droppingProto{}, g)
	go func() {
		for range l.events {
		}
	}()
	go l.run()
	defer l.stop()
	for deadline := time.Now().Add(5 * time.Second); ; {
		mu.Lock()
		got := len(seen)
		mu.Unlock()
		if got >= n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d waits", got)
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]time.Duration(nil), seen[:n]...)
}

func TestALinkThatDropsAtOnceKeepsBackingOff(t *testing.T) {
	got := ceilingsOf(t, time.Hour, 9)
	want := []time.Duration{1, 2, 4, 8, 16, 32, 64, 64, 64}
	for i, w := range want {
		if got[i] != w*time.Millisecond {
			t.Fatalf("ceilings %v, want %v ms", got, want)
		}
	}
}

func TestALinkUpForItsStablePeriodBacksOffFromTheBase(t *testing.T) {
	for i, c := range ceilingsOf(t, time.Nanosecond, 5) {
		if c != time.Millisecond {
			t.Fatalf("wait %d: ceiling %v, want the base", i, c)
		}
	}
}

// slowProto dials in a few milliseconds and counts the dials in flight.
type slowProto struct {
	now, most, dials atomic.Int64
}

func (p *slowProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "s"} }
func (p *slowProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *slowProto) Dial(ctx context.Context, _ string) (Conn, error) {
	n := p.now.Add(1)
	defer p.now.Add(-1)
	for {
		m := p.most.Load()
		if n <= m || p.most.CompareAndSwap(m, n) {
			break
		}
	}
	p.dials.Add(1)
	select {
	case <-time.After(2 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.dials.Load()%3 == 0 {
		return nil, errors.New("refused") // some devices refuse and redial after their backoff
	}
	return &dropping{failed: make(chan error)}, nil
}

func TestTheHostNeverDialsMoreThanItsSlotsAtOnce(t *testing.T) {
	const links, slots = 1000, 8
	h := NewHostWith("t", "test", Reconnect{MaxDials: slots, BackoffBase: time.Millisecond, BackoffCap: 4 * time.Millisecond})
	p := &slowProto{}
	waited := atomic.Int64{}
	ls := make([]*link, links)
	for i := range ls {
		ls[i] = newLink(&pb.ConnectionSpec{ConnectionId: fmt.Sprintf("c%d", i), Type: "s"}, p, h.gate)
		h.links[ls[i].spec.GetConnectionId()] = ls[i]
		go func(l *link) {
			for ev := range l.events {
				if ev.GetState() == pb.LinkState_RECONNECTING && ev.GetReason() == waitingToDial {
					waited.Add(1)
				}
			}
		}(ls[i])
	}
	for _, l := range ls {
		go l.run()
	}
	defer func() {
		for _, l := range ls {
			l.stop()
		}
	}()
	sawWaiting := false
	for deadline := time.Now().Add(60 * time.Second); ; {
		hh, _ := h.Health(context.Background(), &pb.Empty{})
		if hh.GetDialsWaiting() > 0 {
			sawWaiting = true
		}
		if hh.GetDialsInFlight() > slots || hh.GetDialSlots() != slots {
			t.Fatalf("health: %d dials in flight of %d slots", hh.GetDialsInFlight(), hh.GetDialSlots())
		}
		if hh.GetOpenConnections() == links {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d links up", hh.GetOpenConnections(), links)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if most := p.most.Load(); most > slots {
		t.Fatalf("%d dials at once, %d slots", most, slots)
	}
	if !sawWaiting || waited.Load() == 0 {
		t.Fatalf("no link waited for a slot as RECONNECTING (health saw %v, events %d)", sawWaiting, waited.Load())
	}
}

func TestScanPhasesSpreadOverThePeriod(t *testing.T) {
	const period = time.Second
	var bins [10]int
	for range 1000 {
		p := scanPhase(period)
		if p < 0 || p >= period {
			t.Fatalf("phase %v outside [0, %v)", p, period)
		}
		bins[p*10/period]++
	}
	for i, n := range bins {
		if n < 50 {
			t.Fatalf("tenth %d of the period holds %d of 1000 phases: %v", i, n, bins)
		}
	}
	if scanPhase(0) != 0 {
		t.Fatal("a period of 0 has a phase")
	}
}
