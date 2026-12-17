// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"flag"
	"math/rand/v2"
	"runtime"
	"sync/atomic"
	"time"
)

// Reconnect is how a host's links dial their devices: how long one dial may take, how far apart a link's dials are
// after a failure, and how many dials the host makes at once. A gateway may hold thousands of connections; when they
// all need a dial together (the host started, the network came back) the slots and the jittered backoff bring them
// back at a pace rather than all in one instant.
type Reconnect struct {
	// DialTimeout is how long one dial may take.
	DialTimeout time.Duration
	// BackoffBase and BackoffCap bound a link's wait before its next dial: a random time between 0 and
	// min(BackoffCap, BackoffBase·2^n), n the dials that failed (or links that dropped) since it was last stable.
	BackoffBase time.Duration
	BackoffCap  time.Duration
	// StableAfter is how long a link stays up before its backoff starts from BackoffBase again: a device that accepts
	// a connection and drops it at once keeps backing off.
	StableAfter time.Duration
	// MaxDials is how many links dial at once on the host; the others wait for a slot, RECONNECTING.
	// 0 = DialsPerCPU per CPU, at least MinDials.
	MaxDials int
}

const (
	// DefaultDialTimeout, DefaultBackoffBase, DefaultBackoffCap and DefaultStableAfter are a host's Reconnect when
	// it is given none.
	DefaultDialTimeout = 20 * time.Second
	DefaultBackoffBase = time.Second
	DefaultBackoffCap  = 30 * time.Second
	DefaultStableAfter = 60 * time.Second
	// DialsPerCPU and MinDials size the dial slots from the CPU count. A dial mostly waits on the network, so a CPU
	// carries many; a device that does not answer holds its slot for up to DialTimeout.
	DialsPerCPU = 16
	MinDials    = 32
)

// DefaultReconnect is the Reconnect a host has when it is given none.
func DefaultReconnect() Reconnect {
	return Reconnect{DialTimeout: DefaultDialTimeout, BackoffBase: DefaultBackoffBase, BackoffCap: DefaultBackoffCap,
		StableAfter: DefaultStableAfter}
}

// withDefaults fills what is unset (0 or less) from the defaults, and sizes the dial slots.
func (r Reconnect) withDefaults() Reconnect {
	d := DefaultReconnect()
	if r.DialTimeout <= 0 {
		r.DialTimeout = d.DialTimeout
	}
	if r.BackoffBase <= 0 {
		r.BackoffBase = d.BackoffBase
	}
	if r.BackoffCap <= 0 {
		r.BackoffCap = d.BackoffCap
	}
	r.BackoffCap = max(r.BackoffCap, r.BackoffBase)
	if r.StableAfter <= 0 {
		r.StableAfter = d.StableAfter
	}
	if r.MaxDials <= 0 {
		r.MaxDials = max(MinDials, DialsPerCPU*runtime.NumCPU())
	}
	return r
}

// reconnectFlags are the host's command-line settings for its Reconnect (unset = the default).
func reconnectFlags() func() Reconnect {
	dial := flag.Duration("dial-timeout", DefaultDialTimeout, "how long one dial of a device may take")
	base := flag.Duration("backoff-base", DefaultBackoffBase, "a link's first wait before it dials again (jittered, doubling)")
	ceil := flag.Duration("backoff-cap", DefaultBackoffCap, "the longest a link waits before it dials again")
	stable := flag.Duration("stable-after", DefaultStableAfter, "how long a link stays up before its backoff starts again from the first wait")
	dials := flag.Int("max-dials", 0, "how many links dial at once (0 = from the CPU count)")
	return func() Reconnect {
		return Reconnect{DialTimeout: *dial, BackoffBase: *base, BackoffCap: *ceil, StableAfter: *stable, MaxDials: *dials}
	}
}

// randN is a random duration in [0, n].
func randN(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(n) + 1))
}

// backoff is one link's full-jitter exponential backoff.
type backoff struct {
	base, cap time.Duration
	jitter    func(time.Duration) time.Duration // a duration in [0, n]
	attempt   int
}

// ceiling is the longest the next wait may be: min(cap, base·2^attempt).
func (b *backoff) ceiling() time.Duration {
	c := b.base
	for i := 0; i < b.attempt && c < b.cap; i++ {
		c *= 2
	}
	return min(c, b.cap)
}

// next is the wait before the next dial, and counts it.
func (b *backoff) next() time.Duration {
	c := b.ceiling()
	if c < b.cap {
		b.attempt++
	}
	return b.jitter(c)
}

func (b *backoff) reset() { b.attempt = 0 }

// dialGate holds a host's dial slots and counts its links by what they are waiting for.
type dialGate struct {
	cfg        Reconnect
	jitter     func(time.Duration) time.Duration // the links' backoff jitter: a duration in [0, n]
	slots      chan struct{}
	inFlight   atomic.Int64
	waiting    atomic.Int64
	backingOff atomic.Int64
}

func newDialGate(r Reconnect) *dialGate {
	r = r.withDefaults()
	return &dialGate{cfg: r, jitter: randN, slots: make(chan struct{}, r.MaxDials)}
}

// tryAcquire takes a free slot, if there is one.
func (g *dialGate) tryAcquire() bool {
	select {
	case g.slots <- struct{}{}:
		g.inFlight.Add(1)
		return true
	default:
		return false
	}
}

// acquire waits for a slot; false when ctx ends first.
func (g *dialGate) acquire(ctx context.Context) bool {
	g.waiting.Add(1)
	defer g.waiting.Add(-1)
	select {
	case g.slots <- struct{}{}:
		g.inFlight.Add(1)
		return true
	case <-ctx.Done():
		return false
	}
}

func (g *dialGate) release() {
	g.inFlight.Add(-1)
	<-g.slots
}

// sleep waits out a backoff; false when ctx ends first.
func (g *dialGate) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	g.backingOff.Add(1)
	defer g.backingOff.Add(-1)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// scanPhase is when a scan class's second read comes after its first: a random part of its period, so the
// connections of a host do not read in step.
func scanPhase(period time.Duration) time.Duration {
	if period <= 0 {
		return 0
	}
	return randN(period - 1)
}
