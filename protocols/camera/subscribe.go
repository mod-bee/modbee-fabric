// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Subscribe reports a subscription's points: the events' as each comes (at once: Cyclic), where the camera looks at
// the subscription's period, and what does not change in a connection once. Whether the camera is still there is known
// by whatever it answers; one that has said nothing for a while is asked, and a second silence ends the connection
// (Failed), online having read false first.
func (k *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	type point struct {
		it *pb.Item
		a  address
	}
	var told, placed, online []point
	var first []*pb.Value
	now := time.Now().UnixMilli()
	for _, it := range items {
		a, err := addressOf(it.GetAddress())
		switch {
		case err != nil || a.command():
			first = append(first, drv.Bad(it.GetItemId(), drv.QualityBad, now))
		case a.events() && k.c != nil:
			told = append(told, point{it, a})
		case (a.kind == kindPosition || a.kind == kindMoving) && k.motor != nil:
			placed = append(placed, point{it, a})
		case a.kind == kindOnline:
			online = append(online, point{it, a})
			first = append(first, drv.ToValue(it.GetItemId(), true, now))
		default:
			v, err := k.value(ctx, it, a, nil)
			if err != nil {
				return nil, err
			}
			first = append(first, v)
		}
	}
	if len(first) > 0 {
		report(first)
	}
	unlisten := func() {}
	if len(told) > 0 {
		say := func() {
			vals := make([]*pb.Value, len(told))
			for i, p := range told {
				// The events' values are at hand: nothing is asked of the camera, so there is no error.
				vals[i], _ = k.value(ctx, p.it, p.a, nil)
			}
			report(vals)
		}
		unlisten = k.ev.listen(say)
		k.ev.start()
		say()
	}
	period := time.Duration(max(periodMs, 200)) * time.Millisecond
	pctx, cancel := context.WithCancel(ctx)
	look := func() error {
		if len(placed) == 0 {
			return nil
		}
		where, err := k.position(pctx)
		if err != nil {
			return err
		}
		vals := make([]*pb.Value, len(placed))
		for i, p := range placed {
			vals[i], _ = k.value(pctx, p.it, p.a, where)
		}
		report(vals)
		return nil
	}
	go k.follow(pctx, period, look, func() {
		vals := make([]*pb.Value, len(online))
		for i, p := range online {
			vals[i] = drv.ToValue(p.it.GetItemId(), false, time.Now().UnixMilli())
		}
		if len(vals) > 0 {
			report(vals)
		}
	})
	return func() {
		cancel()
		unlisten()
	}, nil
}

// follow calls look every period and asks a camera gone quiet whether it is there, until ctx ends or the camera is
// gone: `gone` is called then, and the connection fails.
func (k *conn) follow(ctx context.Context, period time.Duration, look func() error, gone func()) {
	quiet := pace(period)
	t := time.NewTicker(min(period, quiet))
	defer t.Stop()
	missed := 0
	for {
		err := look()
		if err == nil && k.quiet() >= quiet {
			err = k.alive(ctx)
		}
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			missed = 0
		default:
			// One lost request is no lost camera; a refused sign-in is not tried twice.
			if missed++; missed > 1 || !isSilence(err) {
				gone()
				k.fail(err)
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Cyclic: each report goes on at once (drv.Cyclic), so that a motion as short as two messages is still seen.
func (k *conn) Cyclic() bool { return true }

// Failed yields once when the camera is gone, or no longer takes the sign-in.
func (k *conn) Failed() <-chan error { return k.failed }

func (k *conn) fail(err error) {
	k.once.Do(func() { k.failed <- err })
}
