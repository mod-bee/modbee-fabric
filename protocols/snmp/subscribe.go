// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Subscribe reports a subscription's points: the trap points as each notification comes (at once: Cyclic), the
// objects read with GET at the subscription's period. An agent only tells by a notification; that it is still there
// is known only by asking, so a subscription of nothing else to read asks for sysUpTime, and a connection whose agent
// stops answering fails (Failed) for the host to dial it again. A switch's cabling and traffic are followed beside it, on
// clients of their own.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	var polled, texts []*pb.Item
	s := &sub{conn: c.id, cfg: c.cfg, from: c.from, book: c.book, report: report}
	now := time.Now().UnixMilli()
	var first []*pb.Value
	for _, it := range items {
		p, _, isTrap, err := trapAddress(it.GetAddress())
		switch {
		case err != nil:
			first = append(first, drv.Bad(it.GetItemId(), drv.QualityBad, now))
		case isTrap:
			s.items, s.points = append(s.items, it), append(s.points, p)
			if v := c.book.value(it, p, now); v != nil {
				first = append(first, v)
			}
		case it.GetAddress() == pointCabling || it.GetAddress() == pointTraffic:
			texts = append(texts, it)
		default:
			polled = append(polled, it)
		}
	}
	stop := func() {}
	if len(s.items) > 0 {
		var err error
		if stop, err = listen(c.cfg.trapPort(), s); err != nil {
			return nil, err
		}
	}
	if len(first) > 0 {
		report(first)
	}
	pctx, cancel := context.WithCancel(ctx)
	period := time.Duration(max(periodMs, 100)) * time.Millisecond
	if len(polled) == 0 {
		period = max(period, aliveEvery)
	}
	go c.poll(pctx, polled, period, report)
	for _, it := range texts {
		go c.followText(pctx, it, report)
	}
	return func() {
		cancel()
		stop()
	}, nil
}

// poll reads the GET points every period, at once the first time (or, with none, asks for sysUpTime): the connection
// fails when the agent stops answering.
func (c *conn) poll(ctx context.Context, items []*pb.Item, period time.Duration, report func([]*pb.Value)) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, max(3*period, 5*time.Second))
		var err error
		if len(items) > 0 {
			var vals []*pb.Value
			if vals, err = c.Read(rctx, items); err == nil {
				report(vals)
			}
		} else {
			err = c.alive(rctx)
		}
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				c.fail(err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// alive asks the agent for its sysUpTime.
func (c *conn) alive(ctx context.Context) error {
	defer c.lock(ctx)()
	_, err := c.g.Get([]string{sysUpTime})
	return err
}

// Cyclic: each report goes on at once (drv.Cyclic), a notification's points together.
func (c *conn) Cyclic() bool { return true }

// Failed yields once when the agent stopped answering under a subscription.
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) fail(err error) {
	c.once.Do(func() { c.failed <- err })
}
