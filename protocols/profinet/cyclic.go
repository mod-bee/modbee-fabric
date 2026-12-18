// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"context"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// cyclic: the point is a submodule's cyclic IO data (its inputs, its outputs, IOPS, IOCS), which comes with every
// cycle, not by asking the device.
func (a address) cyclic() bool {
	switch a.kind {
	case kindIn, kindOut, kindIOPS, kindIOCS:
		return true
	}
	return false
}

// Cyclic: each report goes on at once (drv.Cyclic), so that a cycle's inputs reach the core with the cycle.
func (c *conn) Cyclic() bool { return true }

// changes returns a channel that is closed at the next change of the cyclic IO data: a frame of the device that
// brought other inputs or IOCS (controller.DeviceConfig.OnInput), new output data of ours (send), a state change.
func (c *conn) changes() <-chan struct{} {
	c.evMu.Lock()
	defer c.evMu.Unlock()
	if c.next == nil {
		c.next = make(chan struct{})
	}
	return c.next
}

// changed wakes every follow waiting for a change. It never waits: it is called on go-profinet's delivery
// goroutine of the input frames, on its notification goroutine, and with c.mu held.
func (c *conn) changed() {
	c.evMu.Lock()
	if c.next != nil {
		close(c.next)
		c.next = nil
	}
	c.evMu.Unlock()
}

// follow reports the points of the cyclic IO data when a frame changes them, whatever the period asked: go-profinet
// calls OnInput when an input frame brings other data, after Input and ConsumerStatus return it; the points of each
// submodule whose data or status changed since are read and reported at once. Nothing is read while nothing changes.
func (c *conn) follow(ctx context.Context, items []*pb.Item, report func([]*pb.Value)) {
	type sub struct {
		at      slotSub
		in, out bool
		items   []*pb.Item
		last    string
	}
	byAt := map[slotSub]*sub{}
	var subs []*sub
	for _, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil {
			continue
		}
		s := byAt[a.at]
		if s == nil {
			s = &sub{at: a.at}
			byAt[a.at] = s
			subs = append(subs, s)
		}
		s.items = append(s.items, it)
		if a.kind == kindIn || a.kind == kindIOPS {
			s.in = true
		} else {
			s.out = true
		}
	}
	first, was := true, false
	for {
		// taken before the data is looked at: a change while it is looked at wakes the next round
		next := c.changes()
		running := c.running()
		var changed []*pb.Item
		for _, s := range subs {
			img := c.image(s.at, s.in, s.out)
			if first || running != was || img != s.last {
				s.last = img
				changed = append(changed, s.items...)
			}
		}
		first, was = false, running
		if len(changed) > 0 {
			report(c.readAll(ctx, changed))
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
	}
}

// image is a submodule's cyclic data as one string: its inputs and their IOPS as the device last sent them, its
// outputs as they are sent and the device's IOCS of them.
func (c *conn) image(at slotSub, in, out bool) string {
	var b []byte
	if in {
		d, iops, ok := c.dev.Input(at.slot, at.subslot)
		b = append(b, flag(ok), iops)
		b = append(b, d...)
	}
	if out {
		iocs, ok := c.dev.ConsumerStatus(at.slot, at.subslot)
		b = append(b, flag(ok), iocs)
		c.mu.Lock()
		b = append(b, c.outputs[at]...)
		c.mu.Unlock()
	}
	return string(b)
}

func flag(b bool) byte {
	if b {
		return 1
	}
	return 0
}
