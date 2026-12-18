// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// minPoll: a subscription asks the meter at most this often, whatever its period.
const minPoll = time.Second

// Subscribe asks the meter at once, then every period for what it did not answer within the refresh time, and passes
// on what is new: every integration period of an integrated total not passed on yet, oldest first and each stamped
// with its end, so a subscription that starts late or comes back after an outage fills the history (its first read
// asks the whole lookback, the next from the newest period passed on); and each other point when its value or time
// changed.
func (c *conn) Subscribe(_ context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	every := max(time.Duration(periodMs)*time.Millisecond, minPoll)
	ctx, cancel := context.WithCancel(context.Background())
	ps := c.points(items)
	sent := map[*pb.Item]int64{}  // per total, the end of the newest period passed on
	last := map[*pb.Item]string{} // per other point, what was passed on
	poll := func(force bool) {
		periods, failed := c.fetch(ctx, ps, force, c.since(ps, sent))
		var out []*pb.Value
		for _, p := range ps {
			if p == nil || failed[p] != nil {
				continue
			}
			if p.a.kind == kindTotal {
				out = append(out, c.newPeriods(p, periods, sent)...)
				continue
			}
			r, ok := c.Last(p.key)
			if !ok {
				continue
			}
			if was := fmt.Sprint(r.Value, r.At, r.Quality); last[p.it] != was {
				last[p.it] = was
				out = append(out, iec60870.ValueOf(p.it, r))
			}
		}
		if len(out) > 0 {
			send(out)
		}
	}
	go func() {
		poll(false)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.done:
				return
			case <-t.C:
				poll(false)
			}
		}
	}()
	return cancel, nil
}

// since is, per group of these points' totals, the end of the newest period passed on to every one of them; a group
// with a total nothing was passed on for yet is left out, so its read asks the whole lookback.
func (c *conn) since(ps []*point, sent map[*pb.Item]int64) map[string]int64 {
	out, none := map[string]int64{}, map[string]bool{}
	for _, p := range ps {
		if p == nil || p.a.kind != kindTotal {
			continue
		}
		for id := range c.groups([]*point{p}) {
			at := sent[p.it]
			if at == 0 {
				none[id] = true
			}
			if was, ok := out[id]; !ok || at < was {
				out[id] = at
			}
		}
	}
	for id := range none {
		delete(out, id)
	}
	return out
}

// newPeriods are a total's periods newer than the last one passed on, oldest first; without the periods of a request
// made now, its newest kept value when it is newer.
func (c *conn) newPeriods(p *point, periods map[string][]iec102.IntegratedTotals, sent map[*pb.Item]int64) []*pb.Value {
	var out []*pb.Value
	for id, list := range periods {
		g, ok := c.groups([]*point{p})[id]
		if !ok || g.record != p.a.record {
			continue
		}
		for _, period := range list {
			for _, t := range period.Totals {
				if t.Addr != p.a.object {
					continue
				}
				r := c.totalReport(t, period)
				if r.At > sent[p.it] {
					sent[p.it] = r.At
					out = append(out, iec60870.ValueOf(p.it, r))
				}
			}
		}
	}
	if len(out) == 0 {
		if r, ok := c.Last(p.key); ok && r.At > sent[p.it] {
			sent[p.it] = r.At
			out = append(out, iec60870.ValueOf(p.it, r))
		}
	}
	return out
}

// Browse lists what the meter answers: its clock and product, the integrated totals of the load profiles (records 11
// and 12, and the daily billing closures 21) as the connection's totals, and in the REE profile the tariff information
// of the contracts. A record shows its addresses ("11").
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := req.GetFrom()
	if from != "" {
		var record uint8
		if _, err := fmt.Sscanf(from, "%d", &record); err != nil || record == 0 || fmt.Sprint(record) != from {
			return fmt.Errorf("%q is not a record address (11)", from)
		}
		return c.browseRecord(ctx, record, send)
	}
	nodes := []*pb.BrowseNode{
		{Address: "time", Name: "Clock", Readable: true, Writable: c.cfg.ree(), WireType: pb.WireType_DATETIME, Count: 1,
			Description: "The meter's clock; in the REE profile a write sets it"},
		{Address: "product", Name: "Manufacturer and product", Readable: true, WireType: pb.WireType_JSON, Count: 1},
	}
	for _, r := range []struct {
		record uint8
		what   string
	}{{11, "Load profile, integration period 1 (hourly)"}, {12, "Load profile, integration period 2 (quarter hours)"}, {21, "Daily billing closures"}} {
		nodes = append(nodes, &pb.BrowseNode{Address: fmt.Sprint(r.record), Name: fmt.Sprintf("Record %d", r.record), HasChildren: true, Description: r.what})
	}
	if c.cfg.ree() {
		for reg := uint8(134); reg <= 139; reg++ {
			for _, stored := range []bool{false, true} {
				a := addr{kind: kindTariff, record: reg, stored: stored}
				what := "current"
				if stored {
					what = "stored"
				}
				nodes = append(nodes, &pb.BrowseNode{Address: a.key(), Name: fmt.Sprintf("Tariffs of register %d (%s)", reg, what), Readable: true,
					WireType: pb.WireType_JSON, Count: 1, Description: "Contract tariff information: energies, maximum demand, excess power"})
			}
		}
	}
	for i, n := range nodes {
		if req.GetLimit() > 0 && i >= int(req.GetLimit()) {
			return nil
		}
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

// browseRecord lists the integrated total addresses a record holds in the time the connection reads.
func (c *conn) browseRecord(ctx context.Context, record uint8, send func(*pb.BrowseNode) error) error {
	periods, err := c.totals(ctx, group{record: record, family: c.cfg.totals(), first: 1, last: 255}, 0)
	if err != nil {
		if errors.Is(err, iec102.ErrNegative) {
			return nil // the meter holds no such totals
		}
		return refused(err)
	}
	seen := map[uint8]bool{}
	for _, p := range periods {
		for _, t := range p.Totals {
			if seen[t.Addr] {
				continue
			}
			seen[t.Addr] = true
			if err := send(drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("%d/%d", record, t.Addr), Name: fmt.Sprintf("Integrated total %d", t.Addr),
				Parent: fmt.Sprint(record), Readable: true, WireType: pb.WireType_UINT32, Count: 1}, drv.Say("{kind} integrated total of record {record}", "kind", c.cfg.totals(), "record", record))); err != nil {
				return err
			}
		}
	}
	return nil
}
