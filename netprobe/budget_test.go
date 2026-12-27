// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestBudgetSpacesANetwork(t *testing.T) {
	b := NewBudget()
	b.SetRate(netip.MustParsePrefix("10.0.0.0/24"), 20)
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 11 {
		wg.Go(func() {
			done, err := b.Take(context.Background(), netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)}))
			if err != nil {
				t.Error(err)
				return
			}
			done()
		})
	}
	wg.Wait()
	if d := time.Since(start); d < 490*time.Millisecond || d > 900*time.Millisecond {
		t.Fatalf("11 addresses at 20 a second took %s", d)
	}
}

func TestBudgetIsNoFasterThanTheWall(t *testing.T) {
	b := NewBudget()
	b.SetRate(netip.MustParsePrefix("10.0.0.0/24"), 5000)
	if r := b.rate[netip.MustParsePrefix("10.0.0.0/24")]; r != MostRate {
		t.Fatalf("rate %d", r)
	}
}

func TestBudgetAsksOneDeviceOneThingAtATime(t *testing.T) {
	b := NewBudget()
	first, err := b.Take(context.Background(), addr("10.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := b.Take(ctx, addr("10.0.0.1")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second question went to a busy device: %v", err)
	}
	answered := time.Now()
	first()
	second, err := b.Take(context.Background(), addr("10.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	second()
	if d := time.Since(answered); d < 950*time.Millisecond {
		t.Fatalf("the next question came after %s", d)
	}
	time.Sleep(samePause + 50*time.Millisecond)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.busy) != 0 {
		t.Fatalf("%d devices are still kept", len(b.busy))
	}
}

func TestBudgetNeverTouches(t *testing.T) {
	b := NewBudget()
	b.SetNever([]netip.Prefix{netip.MustParsePrefix("10.0.0.8/30")})
	var never ErrNeverTouch
	if _, err := b.Take(context.Background(), addr("10.0.0.9")); !errors.As(err, &never) || never.Addr != addr("10.0.0.9") {
		t.Fatalf("%v", err)
	}
}

// A device asked twice waits between the two; the others of its network do not.
func TestADevicesPauseHoldsUpNobodyElse(t *testing.T) {
	b := NewBudget()
	b.SetRate(netip.MustParsePrefix("10.0.0.0/24"), MostRate)
	var again sync.WaitGroup
	for i := range 5 {
		done, err := b.Take(context.Background(), netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)}))
		if err != nil {
			t.Fatal(err)
		}
		done()
		again.Go(func() {
			if done, err := b.Take(context.Background(), netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)})); err == nil {
				done()
			}
		})
	}
	from := time.Now()
	for i := range 5 {
		done, err := b.Take(context.Background(), netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 101)}))
		if err != nil {
			t.Fatal(err)
		}
		done()
	}
	if took := time.Since(from); took > samePause {
		t.Fatalf("five others waited %v for devices that were asked again", took)
	}
	again.Wait()
}
