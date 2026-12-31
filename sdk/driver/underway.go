// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"sync"
	"time"
)

// underWay counts what is being written, and tells when all of it that was there at a moment has ended.
type underWay struct {
	mu   sync.Mutex
	next uint64
	open map[uint64]struct{}
	wait []*settling
}

type settling struct {
	left map[uint64]struct{}
	done chan struct{}
}

// enter begins one write; the function it returns ends it.
func (u *underWay) enter() func() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.next++
	n := u.next
	if u.open == nil {
		u.open = map[uint64]struct{}{}
	}
	u.open[n] = struct{}{}
	return func() { u.leave(n) }
}

func (u *underWay) leave(n uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.open, n)
	still := u.wait[:0]
	for _, s := range u.wait {
		if delete(s.left, n); len(s.left) == 0 {
			close(s.done)
			continue
		}
		still = append(still, s)
	}
	u.wait = still
}

// ended is closed once every write that is under way now has ended.
func (u *underWay) ended() <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := &settling{left: make(map[uint64]struct{}, len(u.open)), done: make(chan struct{})}
	if len(u.open) == 0 {
		close(s.done)
		return s.done
	}
	for n := range u.open {
		s.left[n] = struct{}{}
	}
	u.wait = append(u.wait, s)
	return s.done
}

// end ends a write that was given back with err. Called off before its device answered, it may still act there, unless the
// driver says that nothing of it was sent (NeverSent): it is under way until its own time is up.
func (u *underWay) end(ctx context.Context, err error, leave func()) {
	var never neverSent
	if until, ok := ctx.Deadline(); ok && err != nil && errors.Is(ctx.Err(), context.Canceled) && !errors.As(err, &never) {
		time.AfterFunc(time.Until(until), leave)
		return
	}
	leave()
}

type neverSent struct{ error }

func (e neverSent) Unwrap() error { return e.error }

// NeverSent marks the error of a write that was called off (its context cancelled) while it waited for its turn: nothing
// of it left for the device.
func NeverSent(err error) error {
	if err == nil {
		return nil
	}
	return neverSent{err}
}
