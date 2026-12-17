// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// isoMillis is how a record dates its message: UTC to the millisecond, as a browser's Date.toISOString writes it.
const isoMillis = "2006-01-02T15:04:05.000Z07:00"

// scanValue is a scan point's value (read as json) for one message: { text, at, count } - the message without its
// terminator, when it arrived, and its place among the messages since the line opened. Two messages are never the same
// value, so the same code read twice is reported twice; a scan point never goes stale and its silence never fails the line.
func scanValue(id uint32, m message) *pb.Value {
	rec := map[string]any{"text": m.text, "at": m.at.UTC().Format(isoMillis), "count": m.n}
	return drv.ToValue(id, rec, m.at.UnixMilli())
}

// Subscribe reports the scan points of a listening line as each message arrives: every message that reaches a scan
// point is one value, none lost between reads and none merged with the one before. The other points are read at the
// period, as the host reads a connection without subscriptions; a read that finds the line failed ends it through
// Failed, and the host dials again.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	var scans, rest []*pb.Item
	var scanPts []*point
	for _, it := range items {
		if p, err := check(it); err == nil && p.scan && c.s.listen {
			scans = append(scans, it)
			scanPts = append(scanPts, p)
			continue
		}
		rest = append(rest, it) // a point that does not check, or a scan on a polling line, reads bad there
	}
	sctx, cancel := context.WithCancel(ctx)
	key := -1
	if len(scans) > 0 {
		key = c.listenScans(scans, scanPts, report)
	}
	if len(rest) > 0 {
		go c.readEvery(sctx, rest, periodMs, report)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			if key >= 0 {
				c.mu.Lock()
				delete(c.listeners, key)
				c.mu.Unlock()
			}
		})
	}, nil
}

// listenScans reports what the scan points hold now (the latest message of each one's filter, else no value yet),
// then each message that reaches them as it arrives. Returns the listener's key.
func (c *conn) listenScans(items []*pb.Item, pts []*point, report func([]*pb.Value)) int {
	var order sync.Mutex // what is known now is reported before any message that arrives after it
	order.Lock()
	defer order.Unlock()
	now := time.Now().UnixMilli()
	known := make([]*pb.Value, len(items))
	c.mu.Lock()
	for i, p := range pts {
		c.watch(p)
		if m := c.latest[p.when]; m != nil {
			known[i] = scanValue(items[i].GetItemId(), *m)
		} else {
			known[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now)
		}
	}
	key := c.nextKey
	c.nextKey++
	c.listeners[key] = func(m message) {
		var vals []*pb.Value
		for i, p := range pts {
			if p.whenRe == nil || p.whenRe.MatchString(m.text) {
				vals = append(vals, scanValue(items[i].GetItemId(), m))
			}
		}
		if len(vals) > 0 {
			order.Lock()
			report(vals)
			order.Unlock()
		}
	}
	c.mu.Unlock()
	report(known)
	return key
}

// readEvery reads the points at the period until the subscription ends or the line fails.
func (c *conn) readEvery(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) {
	period := max(time.Duration(periodMs)*time.Millisecond, time.Millisecond)
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, max(3*period, 5*time.Second))
		vals, err := c.Read(rctx, items)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.fail(err)
			return
		}
		report(vals)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// fail ends the connection with why: the host's watcher (Failed) closes it and dials again.
func (c *conn) fail(why error) {
	select {
	case c.failed <- why:
	default: // a failure is already waiting to be taken
	}
}
