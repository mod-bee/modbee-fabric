// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// batchMax: values per ValueBatch (G0: ~1,000 values per batch costs ~1 % of a core at 20k values/s).
const batchMax = 1000

// gatherWindow: how long a native subscription's reports are gathered into one batch (a full batch goes at once).
const gatherWindow = 20 * time.Millisecond

// Subscribe: the core says, per connection, which scan classes exist and which items are read in which; the host
// reads each class at its period (or subscribes natively, OPC UA) and sends only what changed — value or quality.
// One stream per core; ending it ends every scan it set up.
func (h *Host) Subscribe(stream SubscribeStream) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	out := &sender{stream: stream}
	subs := map[string]*subscription{}
	defer func() {
		for _, s := range subs {
			s.stopAll()
		}
	}()
	for {
		ctl, err := stream.Recv()
		if err != nil {
			return nil // the core ended the stream
		}
		s := subs[ctl.GetConnectionId()]
		if s == nil {
			s = newSubscription(h, ctl.GetConnectionId(), out)
			subs[ctl.GetConnectionId()] = s
		}
		s.apply(ctx, ctl)
	}
}

type sender struct {
	mu     sync.Mutex
	stream SubscribeStream
}

func (s *sender) send(conn string, vals []*pb.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for start := 0; start < len(vals); start += batchMax {
		_ = s.stream.Send(&pb.ValueBatch{ConnectionId: conn, Values: vals[start:min(start+batchMax, len(vals))]})
	}
}

type assigned struct {
	item  *pb.Item
	class string
}

type subscription struct {
	host    *Host
	conn    string
	out     *sender
	mu      sync.Mutex
	classes map[string]uint32
	items   map[uint32]assigned
	last    map[uint32]*pb.Value
	runners map[string]context.CancelFunc
	// start runs one class until its context ends.
	start func(ctx context.Context, class string, periodMs uint32)
}

func newSubscription(h *Host, conn string, out *sender) *subscription {
	s := &subscription{host: h, conn: conn, out: out, classes: map[string]uint32{},
		items: map[uint32]assigned{}, last: map[uint32]*pb.Value{}, runners: map[string]context.CancelFunc{}}
	s.start = s.runClass
	return s
}

// apply takes a control message: only the classes it changes start again (a class whose period changed, that came
// or went, or whose items changed); every other class reads on undisturbed.
func (s *subscription) apply(ctx context.Context, ctl *pb.SubscriptionCtl) {
	s.mu.Lock()
	defer s.mu.Unlock()
	touched := map[string]bool{}
	if len(ctl.GetScanClasses()) > 0 {
		next := map[string]uint32{}
		for _, c := range ctl.GetScanClasses() {
			if c.GetPeriodMs() > 0 {
				next[c.GetName()] = c.GetPeriodMs()
			}
		}
		for name, period := range s.classes {
			if next[name] != period {
				touched[name] = true
			}
		}
		for name := range next {
			if _, had := s.classes[name]; !had {
				touched[name] = true
			}
		}
		s.classes = next
	}
	for _, id := range ctl.GetRemove() {
		if a, ok := s.items[id]; ok {
			touched[a.class] = true
		}
		delete(s.items, id)
		delete(s.last, id)
	}
	for _, a := range ctl.GetAdd() {
		id := a.GetItem().GetItemId()
		if was, ok := s.items[id]; ok {
			touched[was.class] = true
		}
		s.items[id] = assigned{item: a.GetItem(), class: a.GetScanClass()}
		touched[a.GetScanClass()] = true
		delete(s.last, id) // a re-added item reports its value again
	}
	for class := range touched {
		if cancel := s.runners[class]; cancel != nil {
			cancel()
			delete(s.runners, class)
		}
		if period, ok := s.classes[class]; ok {
			rctx, cancel := context.WithCancel(ctx)
			s.runners[class] = cancel
			go s.start(rctx, class, period)
		}
	}
}

func (s *subscription) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, cancel := range s.runners {
		cancel()
		delete(s.runners, c)
	}
}

func (s *subscription) itemsOf(class string) []*pb.Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*pb.Item
	for _, a := range s.items {
		if a.class == class {
			out = append(out, a.item)
		}
	}
	return out
}

// changed keeps the values that differ from the last ones sent, and remembers them.
func (s *subscription) changed(vals []*pb.Value) []*pb.Value {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*pb.Value
	for _, v := range vals {
		if _, still := s.items[v.GetItemId()]; !still {
			continue
		}
		if prev := s.last[v.GetItemId()]; prev != nil && SameValue(prev, v) {
			continue
		}
		s.last[v.GetItemId()] = v
		out = append(out, v)
	}
	return out
}

// sayPace says when a class's scan takes longer than its period (its points are read less often than asked) and when
// it keeps its period again; it returns whether the class is slow now.
func (s *subscription) sayPace(class string, period, took time.Duration, slow bool) bool {
	now := took > period
	switch {
	case now && !slow:
		say(slog.LevelWarn, s.conn, "scan takes longer than its period", "class", class, "period", period.String(), "took", took.Round(time.Millisecond).String())
	case !now && slow:
		say(slog.LevelInfo, s.conn, "scan keeps its period again", "class", class, "period", period.String(), "took", took.Round(time.Millisecond).String())
	}
	return now
}

func (s *subscription) report(vals []*pb.Value) {
	if ch := s.changed(vals); len(ch) > 0 {
		s.out.send(s.conn, ch)
	}
}

// runClass reads one scan class at its period. A connection that subscribes natively (OPC UA) reports changes
// itself; the subscription is made again whenever the connection is (a reconnect makes a new session). The first read
// is at once, the second at a random part of the period (scanPhase) and the rest a period apart, so the connections
// of a host do not read in step. A connection that comes or goes is followed at once (link.changes): its native
// subscription made, or a read, without waiting for the period. A native subscription's reports are gathered for
// gatherWindow, unless the connection is Cyclic: then each goes at once.
func (s *subscription) runClass(ctx context.Context, class string, periodMs uint32) {
	items := s.itemsOf(class)
	if len(items) == 0 {
		return
	}
	rs := newReadSet(items)
	gathered := newGatherer(s.report, gatherWindow)
	defer gathered.stop()
	period := time.Duration(periodMs) * time.Millisecond
	phase := time.NewTimer(scanPhase(period))
	defer phase.Stop()
	next := phase.C
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	var stopNative func()
	nativeGen := -1
	reread := false // the native subscription's connection was lost and recovers: read its items once it is back
	slow := false
	defer func() {
		if stopNative != nil {
			stopNative()
		}
	}()
	for {
		var moved <-chan struct{}
		l, err := s.host.link(s.conn)
		if err == nil {
			moved = l.changes()
			conn, gen, lost := l.held()
			if sub, ok := conn.(Subscriber); ok && conn != nil {
				switch {
				case lost:
					// recovering on its own (Recoverer): its subscriptions are kept, its items not connected until
					// it is back, and read then
					gathered.send()
					s.report(allBad(items, QualityNotConnected, time.Now().UnixMilli()))
					reread = gen == nativeGen
				case gen == nativeGen && reread:
					reread = false
					rctx, cancel := context.WithTimeout(ctx, time.Duration(max(periodMs*3, 5000))*time.Millisecond)
					vals := l.readSet(rctx, rs, gathered.add)
					cancel()
					gathered.send()
					s.report(vals)
				case gen != nativeGen:
					reread = false
					if stopNative != nil {
						stopNative()
						stopNative = nil
					}
					report := func(v []*pb.Value) { bitValues(rs.byID, v); gathered.add(v) }
					if cy, ok := conn.(Cyclic); ok && cy.Cyclic() {
						report = func(v []*pb.Value) { bitValues(rs.byID, v); s.report(v) }
					}
					if stop, err := sub.Subscribe(ctx, rs.whole, periodMs, report); err == nil {
						stopNative, nativeGen = stop, gen
					} else {
						l.fail(err)
					}
				}
			} else {
				if conn == nil && stopNative != nil {
					stopNative()
					stopNative, nativeGen = nil, -1
				}
				rctx, cancel := context.WithTimeout(ctx, time.Duration(max(periodMs*3, 5000))*time.Millisecond)
				began := time.Now()
				vals := l.readSet(rctx, rs, gathered.add)
				cancel()
				gathered.send()
				s.report(vals)
				slow = s.sayPace(class, period, time.Since(began), slow)
			}
		} else {
			s.report(allBad(items, QualityNotConnected, time.Now().UnixMilli()))
		}
		select {
		case <-ctx.Done():
			return
		case <-moved: // connected or lost: subscribe, read or say so now
		case <-next:
			if tick == nil {
				tick = time.NewTicker(period)
				next = tick.C
			}
		}
	}
}

// gatherer gathers reports that come one by one (a native subscription's) into batches: what came within its window
// goes together, and a full batch goes at once. Once stopped, a report goes as it comes.
type gatherer struct {
	mu      sync.Mutex
	window  time.Duration
	pending []*pb.Value
	timer   *time.Timer
	stopped bool
	flush   func([]*pb.Value)
}

func newGatherer(flush func([]*pb.Value), window time.Duration) *gatherer {
	return &gatherer{flush: flush, window: window}
}

func (g *gatherer) add(vals []*pb.Value) {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		g.flush(vals)
		return
	}
	g.pending = append(g.pending, vals...)
	if len(g.pending) < batchMax {
		if g.timer == nil {
			g.timer = time.AfterFunc(g.window, g.send)
		}
		g.mu.Unlock()
		return
	}
	out := g.take()
	g.mu.Unlock()
	g.flush(out)
}

// send sends what is gathered.
func (g *gatherer) send() {
	g.mu.Lock()
	out := g.take()
	g.mu.Unlock()
	if len(out) > 0 {
		g.flush(out)
	}
}

func (g *gatherer) stop() {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	g.send()
}

// take empties the batch (the caller holds the lock).
func (g *gatherer) take() []*pb.Value {
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	out := g.pending
	g.pending = nil
	return out
}
