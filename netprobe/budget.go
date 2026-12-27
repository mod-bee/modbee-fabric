// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

const (
	// UsualRate is how many addresses of one network are asked in a second; MostRate is as fast as it can be set.
	UsualRate = 5
	MostRate  = 50
	// samePause is the least time between two questions to one device.
	samePause = time.Second
)

// Budget spaces out what is sent: so many questions a second in one network, and never two at once to one device. The
// tools, the scans and the watching of a gateway share one, so together they are no faster than each may be alone.
type Budget struct {
	mu   sync.Mutex
	next map[netip.Prefix]time.Time
	busy map[netip.Addr]*device
	// never are the addresses nothing is sent to.
	never []netip.Prefix
	rate  map[netip.Prefix]int
}

type device struct {
	turn chan struct{}
	free time.Time
	// wanted is how many wait for it or have it.
	wanted int
}

func NewBudget() *Budget {
	return &Budget{next: map[netip.Prefix]time.Time{}, busy: map[netip.Addr]*device{}, rate: map[netip.Prefix]int{}}
}

// SetNever names the devices and ranges nothing here may touch.
func (b *Budget) SetNever(never []netip.Prefix) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.never = append([]netip.Prefix(nil), never...)
}

// SetRate sets how many addresses of a network are asked in a second (UsualRate where it is not set).
func (b *Budget) SetRate(network netip.Prefix, perSecond int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rate[network.Masked()] = max(1, min(perSecond, MostRate))
}

// ErrNeverTouch: the address is one that nothing is sent to.
type ErrNeverTouch struct{ Addr netip.Addr }

func (e ErrNeverTouch) Error() string { return e.Addr.String() + " is marked: never touch" }

// Take waits for the turn to ask `to` something. done, called once the answer is in, lets the next question to it go.
func (b *Budget) Take(ctx context.Context, to netip.Addr) (done func(), err error) {
	b.mu.Lock()
	for _, p := range b.never {
		if p.Contains(to) {
			b.mu.Unlock()
			return nil, ErrNeverTouch{to}
		}
	}
	d := b.busy[to]
	if d == nil {
		d = &device{turn: make(chan struct{}, 1)}
		b.busy[to] = d
	}
	d.wanted++
	b.mu.Unlock()
	leave := func() {
		b.mu.Lock()
		if d.wanted--; d.wanted == 0 && time.Now().After(d.free) {
			delete(b.busy, to)
		}
		b.mu.Unlock()
	}
	select {
	case d.turn <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	// The device's own pause first, and only then a turn of the network's: the others do not wait for it.
	err = sleep(ctx, time.Until(d.free))
	if err == nil {
		err = sleep(ctx, b.slot(to))
	}
	if err != nil {
		<-d.turn
		leave()
		return nil, err
	}
	return sync.OnceFunc(func() {
		b.mu.Lock()
		d.free = time.Now().Add(samePause)
		b.mu.Unlock()
		<-d.turn
		leave()
		time.AfterFunc(samePause+time.Millisecond, func() {
			b.mu.Lock()
			if b.busy[to] == d && d.wanted == 0 {
				delete(b.busy, to)
			}
			b.mu.Unlock()
		})
	}), nil
}

// slot reserves the network's next moment, and says how long that is away.
func (b *Budget) slot(to netip.Addr) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	network, rate := netip.PrefixFrom(to, 24).Masked(), UsualRate
	for p, r := range b.rate {
		if p.Contains(to) {
			network, rate = p, r
		}
	}
	now := time.Now()
	at := b.next[network]
	if at.Before(now) {
		at = now
	}
	b.next[network] = at.Add(time.Second / time.Duration(rate))
	for p, t := range b.next {
		if t.Before(now) {
			delete(b.next, p)
		}
	}
	return at.Sub(now)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
