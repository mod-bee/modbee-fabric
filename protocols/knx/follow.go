// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

// Following the bus (knx.go): each group address's last telegram, the reads at start and the refreshes, at most
// readsPerSecond a second.

import (
	"context"
	"errors"
	"time"

	knx "github.com/otfabric/go-knx"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// groupState is what the bus last carried for one group address: its bytes, each point decoding them as its own
// datapoint type.
type groupState struct {
	value    []byte    // nil until a telegram came
	at       time.Time // when it came
	since    time.Time // when the group address was first followed
	lastRead time.Time // when the gateway last asked the bus for it
	queued   bool
	policies map[int][]policy // each subscription's points' for this group address
}

// busRead is a read for the bus: a start one is dropped when a telegram came meanwhile.
type busRead struct {
	ga    knx.GroupAddress
	start bool
}

// follow keeps (for the connection's life) the telegrams of a group address not followed yet.
func (c *conn) follow(ga knx.GroupAddress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.state[ga]; !ok {
		c.state[ga] = &groupState{since: time.Now(), policies: map[int][]policy{}}
	}
}

// onValue is a telegram for a group address (or the answer to the gateway's own read): its value now, reported to
// subscribers. A group address nothing follows is not kept.
func (c *conn) onValue(ga knx.GroupAddress, data []byte, at time.Time) {
	if data == nil {
		return
	}
	c.mu.Lock()
	s := c.state[ga]
	if s == nil {
		c.mu.Unlock()
		return
	}
	s.value, s.at = append([]byte(nil), data...), at
	ls := make([]func(knx.GroupAddress), 0, len(c.listeners))
	for _, l := range c.listeners {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		l(ga)
	}
}

// reported is an item's value as the bus last carried it, or bad when no telegram ever came for it.
func (c *conn) reported(it *pb.Item, p point) *pb.Value {
	c.mu.Lock()
	s := c.state[p.ga]
	var v []byte
	var at time.Time
	if s != nil {
		v, at = s.value, s.at
	}
	c.mu.Unlock()
	if v == nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
	}
	x, err := valueOf(p, v, it.GetWireType())
	if err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, at.UnixMilli())
	}
	return drv.ToValue(it.GetItemId(), x, at.UnixMilli())
}

// slot waits for the next read the rate allows.
func (c *conn) slot(ctx context.Context) error {
	c.slotMu.Lock()
	now := time.Now()
	at := c.nextAt
	if at.Before(now) {
		at = now
	}
	c.nextAt = at.Add(c.gap)
	c.slotMu.Unlock()
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return errors.New("the connection is closed")
	case <-t.C:
		return nil
	}
}

// ask reads a group address on the bus (a GroupValueRead), within the rate: the answer is the group's value. A group
// address no device answers is no answer, not a failed link; only a tunnel the gateway no longer confirms is.
func (c *conn) ask(ctx context.Context, ga knx.GroupAddress) (bool, error) {
	if err := c.slot(ctx); err != nil {
		return false, err
	}
	c.mu.Lock()
	if s := c.state[ga]; s != nil {
		s.lastRead = time.Now()
	}
	c.mu.Unlock()
	v, err := c.pc.Read(ctx, ga)
	if err != nil || v == nil {
		if gone := c.gone(); gone != nil {
			return false, gone
		}
		return false, nil
	}
	c.onValue(ga, v, time.Now())
	return true, nil
}

// Read answers each point's last telegram; a point none came for yet is asked for on the bus, and reads bad when no
// device answers.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		p, err := pointOf(it)
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		if p.m != nil {
			if out[i], err = c.readManaged(ctx, it, p); err != nil {
				return nil, err
			}
			continue
		}
		c.follow(p.ga)
		if v := c.reported(it, p); v.GetQuality() == drv.QualityGood {
			out[i] = v
			continue
		}
		if _, err := c.ask(ctx, p.ga); err != nil {
			return nil, err
		}
		out[i] = c.reported(it, p)
	}
	return out, nil
}

// enqueue puts a read for the bus in the connection's queue, once per group address at a time.
func (c *conn) enqueue(r busRead) {
	c.mu.Lock()
	s := c.state[r.ga]
	if s == nil || s.queued {
		c.mu.Unlock()
		return
	}
	s.queued = true
	c.mu.Unlock()
	select {
	case c.queue <- r:
	default:
		c.mu.Lock()
		s.queued = false
		c.mu.Unlock()
	}
}

// reader sends the queued reads, at most readsPerSecond a second.
func (c *conn) reader() {
	for {
		select {
		case <-c.done:
			return
		case r := <-c.queue:
			c.mu.Lock()
			s := c.state[r.ga]
			skip := s == nil || (r.start && s.value != nil)
			if s != nil {
				s.queued = false
			}
			c.mu.Unlock()
			if skip {
				continue
			}
			if _, err := c.ask(c.ctx, r.ga); err != nil {
				if c.ctx.Err() == nil {
					c.fail(err)
				}
				return
			}
		}
	}
}

// due says whether a group address's refresh is due now under any of its subscriptions' policies.
func due(s *groupState, now time.Time) bool {
	for _, ps := range s.policies {
		for _, p := range ps {
			if refreshDue(s, p, now) {
				return true
			}
		}
	}
	return false
}

// refreshDue: one point's policy says the group address is due for a refresh.
func refreshDue(s *groupState, p policy, now time.Time) bool {
	last := s.since
	switch p.refresh {
	case refreshIfSilent:
		// Silent: no telegram, and no read of the gateway's own, for the period.
		if s.at.After(last) {
			last = s.at
		}
	case refreshEvery:
	default:
		return false
	}
	if s.lastRead.After(last) {
		last = s.lastRead
	}
	return now.Sub(last) >= p.every
}

// refreshTick is how often the refresh policies are looked at.
const refreshTick = time.Second

// refresher queues the refreshes that are due.
func (c *conn) refresher() {
	t := time.NewTicker(refreshTick)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			var gas []knx.GroupAddress
			c.mu.Lock()
			for ga, s := range c.state {
				if !s.queued && due(s, now) {
					gas = append(gas, ga)
				}
			}
			c.mu.Unlock()
			for _, ga := range gas {
				c.enqueue(busRead{ga: ga})
			}
		}
	}
}

// Subscribe reports these items' values: each one's last telegram now (bad when none came yet - then read on the bus
// when the point reads at start), then every telegram for its group address as it comes, and the refreshes; the
// management points are asked on the period.
func (c *conn) Subscribe(_ context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	type sub struct {
		it *pb.Item
		p  point
	}
	byGroup := map[knx.GroupAddress][]sub{}
	pols := map[knx.GroupAddress][]policy{}
	starts := map[knx.GroupAddress]bool{}
	var now []*pb.Value
	var asked []*pb.Item // management points, asked on the period
	var askedPoints []point
	for _, it := range items {
		p, err := pointOf(it)
		if err == nil && p.m != nil {
			asked, askedPoints = append(asked, it), append(askedPoints, p)
			continue
		}
		var pol policy
		if err == nil {
			pol, err = c.cfg.policyOf(it)
		}
		if err != nil {
			now = append(now, drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()))
			continue
		}
		c.follow(p.ga)
		if pol.readAtStart {
			starts[p.ga] = true
		}
		byGroup[p.ga] = append(byGroup[p.ga], sub{it, p})
		pols[p.ga] = append(pols[p.ga], pol)
	}
	c.mu.Lock()
	key := c.next
	c.next++
	for ga, pol := range pols {
		c.state[ga].policies[key] = pol
	}
	c.listeners[key] = func(ga knx.GroupAddress) {
		subs := byGroup[ga]
		if len(subs) == 0 {
			return
		}
		vals := make([]*pb.Value, 0, len(subs))
		for _, s := range subs {
			vals = append(vals, c.reported(s.it, s.p))
		}
		send(vals)
	}
	c.mu.Unlock()
	for _, subs := range byGroup {
		for _, s := range subs {
			now = append(now, c.reported(s.it, s.p))
		}
	}
	send(now)
	for ga := range starts {
		c.enqueue(busRead{ga: ga, start: true})
	}
	stopAsking := func() {}
	if len(asked) > 0 {
		stopAsking = c.pollManaged(asked, askedPoints, periodMs, send)
	}
	return func() {
		stopAsking()
		c.mu.Lock()
		delete(c.listeners, key)
		for ga := range pols {
			if s := c.state[ga]; s != nil {
				delete(s.policies, key)
			}
		}
		c.mu.Unlock()
	}, nil
}
