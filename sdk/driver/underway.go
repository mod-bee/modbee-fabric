// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// underWay counts what is being written over one connection, and tells when all of it that was there at a moment has
// ended. It outlives the link: a connection opened again waits for what the one before it left.
type underWay struct {
	lines lines
	mu    sync.Mutex
	next  uint64
	open  map[uint64]struct{}
	wait  []*settling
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

// asked: somebody waits for the end of what is under way.
func (u *underWay) asked() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.wait) > 0
}

// end ends a write as its driver gave it back. One called off may still act in the device, whatever the driver answered,
// unless it says that nothing of the write was sent (NeverSent): it is under way until its own time is up. And none has
// ended while bytes of it may still be in the line.
func (u *underWay) end(ctx context.Context, got answer, err error, leave func()) {
	var never neverSent
	if errors.As(err, &never) {
		leave()
		return
	}
	var rest time.Duration
	if until, ok := ctx.Deadline(); ok && errors.Is(ctx.Err(), context.Canceled) {
		rest, got = time.Until(until), silent
	}
	if ctx.Err() != nil && got == vague {
		got = silent // refused for want of time
	}
	if rest <= 0 && len(u.lines.loaded(got)) == 0 {
		leave()
		return
	}
	go func() {
		time.Sleep(rest)
		u.lines.clear(got, u.asked)
		leave()
	}()
}

// answer is what is known of a write's outcome.
type answer int

const (
	// plain: the device took it or said why not.
	plain answer = iota
	// vague: refused without a cause; it may have been the driver, for want of an answer.
	vague
	// silent: nothing answered.
	silent
)

func answerOf(res []*pb.WriteStatus, err error) answer {
	if err != nil {
		return silent
	}
	got := plain
	for _, st := range res {
		switch c := st.GetCause(); {
		case st.GetOk():
		case c == nil:
			got = max(got, vague)
		case c.GetScheme() == CauseDriver && c.GetCode() == CauseNoAnswer:
			return silent
		}
	}
	return got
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
