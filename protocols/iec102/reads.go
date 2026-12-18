// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/client"
	"github.com/otfabric/go-iec60870-5/iec102/ree"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// storedTariffs: how far back the stored tariff information is read (the billing periods of a year and a month).
const storedTariffs = 400 * 24 * time.Hour

// group is one request for integrated totals: a record, a family, the newest of a time or the oldest period, and the
// range of addresses its points name.
type group struct {
	record      uint8
	family      string
	oldest      bool
	first, last uint8
}

func (g group) id() string {
	return fmt.Sprintf("totals/%d/%s/%v/%d-%d", g.record, g.family, g.oldest, g.first, g.last)
}

// totalKey is where a point's newest integrated total is kept: the address with its family and period.
func totalKey(record, object uint8, family string, oldest bool) string {
	k := fmt.Sprintf("%d/%d#%s", record, object, family)
	if oldest {
		k += "#oldest"
	}
	return k
}

// point is an item as the driver reads it.
type point struct {
	it  *pb.Item
	a   addr
	o   options
	key string // where its value is kept
}

// points reads the items; one that is not a point is nil.
func (c *conn) points(items []*pb.Item) []*point {
	out := make([]*point, len(items))
	for i, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil {
			continue
		}
		o, err := pointOptions(it.GetOptionsJson())
		if err != nil {
			continue
		}
		p := &point{it: it, a: a, o: o, key: a.key()}
		if a.kind == kindTotal {
			p.key = totalKey(a.record, a.object, c.family(o), o.oldest)
		}
		out[i] = p
	}
	return out
}

func (c *conn) family(o options) string {
	if o.totals != "" {
		return o.totals
	}
	return c.cfg.totals()
}

// groups are the requests for integrated totals the points need: one per record, family and period, over the range
// of their addresses.
func (c *conn) groups(ps []*point) map[string]group {
	out := map[string]group{}
	byKind := map[string]*group{}
	for _, p := range ps {
		if p == nil || p.a.kind != kindTotal {
			continue
		}
		k := fmt.Sprintf("%d/%s/%v", p.a.record, c.family(p.o), p.o.oldest)
		g, ok := byKind[k]
		if !ok {
			g = &group{record: p.a.record, family: c.family(p.o), oldest: p.o.oldest, first: p.a.object, last: p.a.object}
			byKind[k] = g
		}
		g.first, g.last = min(g.first, p.a.object), max(g.last, p.a.object)
	}
	for _, g := range byKind {
		out[g.id()] = *g
	}
	return out
}

// fresh: a request answered within the connection's refresh time is not asked again.
func (c *conn) fresh(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.read[id]
	return ok && time.Since(at) < c.cfg.refresh()
}

func (c *conn) answered(id string) {
	c.mu.Lock()
	c.read[id] = time.Now()
	c.mu.Unlock()
}

// rangeAsked, when set (by a test), is told the start of each time range read.
var rangeAsked func(record uint8, from time.Time)

// totals asks the meter for a group's integration periods and keeps each address's newest; the periods are returned
// oldest first. A time range starts the lookback ago, or at since (Unix milliseconds, the end of the newest period
// already had) when that is later: the range holds its ends, so that period comes again with any newer.
func (c *conn) totals(ctx context.Context, g group, since int64) ([]iec102.IntegratedTotals, error) {
	fam := families[g.family]
	q := iec102.Read{First: g.first, Last: g.last}
	if g.oldest {
		q.T = fam.oldestRead
	} else {
		now := time.Now()
		from := now.Add(-c.cfg.lookback())
		if at := time.UnixMilli(since); since > 0 && at.After(from) {
			from = at
		}
		if rangeAsked != nil {
			rangeAsked(g.record, from)
		}
		q.T, q.From, q.To = fam.rangeRead, iec102.TimeAOf(from, c.loc), iec102.TimeAOf(now, c.loc)
	}
	var periods []iec102.IntegratedTotals
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		periods, err = c.cl.ReadTotals(ctx, g.record, q)
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(periods, func(i, j int) bool { return c.end(periods[i].Time) < c.end(periods[j].Time) })
	for _, p := range periods {
		for _, t := range p.Totals {
			if t.Addr >= g.first && t.Addr <= g.last {
				c.Keep(totalKey(g.record, t.Addr, g.family, g.oldest), c.totalReport(t, p))
			}
		}
	}
	c.answered(g.id())
	return periods, nil
}

// end is the end of an integration period in Unix milliseconds (now for a time the meter does not give).
func (c *conn) end(t iec102.TimeA) int64 {
	if at, ok := t.Time(c.loc); ok && !t.Invalid {
		return at.UnixMilli()
	}
	return iec60870.NowMs()
}

// totalReport is one integrated total of a period: its reading, stamped with the end of the period, with its quality
// as the gateway's (invalid is bad, adjusted or a carry uncertain) and every flag for a point read as JSON.
func (c *conn) totalReport(t iec102.IntegratedTotal, p iec102.IntegratedTotals) iec60870.Report {
	var q uint32 = drv.QualityGood
	switch {
	case t.Quality.IV():
		q = drv.QualityBad
	case t.Quality.CA() || t.Quality.CY():
		q = drv.QualityLastKnown
	}
	at := c.end(p.Time)
	f := map[string]any{"value": int64(t.Value), "periodEnd": time.UnixMilli(at).UTC().Format(time.RFC3339), "invalid": t.Quality.IV(),
		"adjusted": t.Quality.CA(), "carry": t.Quality.CY(), "quality": int64(t.Quality)}
	if c.cfg.ree() {
		rq := ree.Quality(t.Quality)
		f["timeVerified"], f["parametersChanged"] = rq.Has(ree.QualityVH), rq.Has(ree.QualityMP)
		f["intrusion"], f["incomplete"] = rq.Has(ree.QualityIN), rq.Has(ree.QualityAL)
	} else {
		f["sequence"] = int64(t.Quality.Seq())
	}
	if p.Signed {
		f["signature"] = int64(t.Signature)
	}
	return iec60870.Report{Value: int64(t.Value), Quality: q, At: at, Fields: f}
}

// singles asks the meter for a list's single points and keeps each address's newest.
func (c *conn) singles(ctx context.Context, record uint8) error {
	var sps []iec102.SinglePoint
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		sps, err = c.cl.ReadSinglePoints(ctx, record, nil, nil)
		return err
	})
	if err != nil {
		return err
	}
	newest := map[uint8]iec102.SinglePoint{}
	for _, sp := range sps {
		if o, ok := newest[sp.Addr]; !ok || c.end(sp.Time.TimeA) >= c.end(o.Time.TimeA) {
			newest[sp.Addr] = sp
		}
	}
	for a, sp := range newest {
		at := c.endB(sp.Time)
		c.Keep(addr{kind: kindSingle, record: record, object: a}.key(), iec60870.Report{Value: sp.On, Quality: drv.QualityGood, At: at,
			Fields: map[string]any{"value": sp.On, "qualifier": int64(sp.Qualifier), "time": time.UnixMilli(at).UTC().Format(time.RFC3339Nano)}})
	}
	c.answered(fmt.Sprintf("sp/%d", record))
	return nil
}

func (c *conn) endB(t iec102.TimeB) int64 {
	if at, ok := t.Time(c.loc); ok && !t.Invalid {
		return at.UnixMilli()
	}
	return iec60870.NowMs()
}

// clock reads the meter's clock.
func (c *conn) clock(ctx context.Context) error {
	var t iec102.TimeB
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		t, err = c.cl.ReadTime(ctx)
		return err
	})
	if err != nil {
		return err
	}
	now := iec60870.NowMs()
	ms := c.endB(t)
	c.Keep("time", iec60870.Report{Value: ms, Quality: drv.QualityGood, At: now,
		Fields: map[string]any{"time": time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), "summerTime": t.SummerTime, "invalid": t.Invalid}})
	c.answered("time")
	return nil
}

// product reads the meter's manufacturer and product specification.
func (c *conn) product(ctx context.Context) error {
	var p iec102.ProductSpec
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		p, err = c.cl.ReadProductSpec(ctx)
		return err
	})
	if err != nil {
		return err
	}
	now := iec60870.NowMs()
	c.Keep("product", iec60870.Report{Value: fmt.Sprintf("manufacturer %d, product %d, standard %d", p.Manufacturer, p.Product, p.Standard),
		Quality: drv.QualityGood, At: now, Fields: map[string]any{"manufacturer": int64(p.Manufacturer), "product": int64(p.Product), "standard": int64(p.Standard)}})
	c.answered("product")
	return nil
}

// tariffs reads a contract register's tariff information (REE): its current values, or the stored ones of the last
// year.
func (c *conn) tariffs(ctx context.Context, a addr) error {
	if !c.cfg.ree() {
		return errors.New("tariff information is part of the REE profile")
	}
	req := ree.Request{T: ree.C_TA_VC_2}
	if a.stored {
		now := time.Now()
		req = ree.Request{T: ree.C_TA_VM_2, From: iec102.TimeAOf(now.Add(-storedTariffs), c.loc), To: iec102.TimeAOf(now, c.loc)}
	}
	var answers []*iec102.ASDU
	err := c.session(ctx, func(ctx context.Context) error {
		var err error
		answers, err = c.cl.Request(ctx, iec102.New(iec102.CauseActivation, uint16(c.cfg.CommonAddress), a.record, req), client.UntilTermination)
		return err
	})
	if err != nil {
		return err
	}
	var records []any
	for _, x := range answers {
		if ti, ok := x.Body.(ree.TariffInfo); ok && x.Record == a.record {
			for _, r := range ti.Records {
				records = append(records, c.tariffRecord(r))
			}
		}
	}
	now := iec60870.NowMs()
	c.Keep(a.key(), iec60870.Report{Value: fmt.Sprintf("%d records", len(records)), Quality: drv.QualityGood, At: now,
		Fields: map[string]any{"register": int64(a.record), "records": records}})
	c.answered(a.key())
	return nil
}

func (c *conn) tariffRecord(r ree.TariffRecord) map[string]any {
	at := func(t iec102.TimeA) string { return time.UnixMilli(c.end(t)).UTC().Format(time.RFC3339) }
	return map[string]any{"address": int64(r.Addr),
		"activeAbsolute": int64(r.ActiveAbs), "activeIncrement": int64(r.ActiveInc), "activeQuality": int64(r.ActiveQual),
		"reactiveInductiveAbsolute": int64(r.ReactiveIndAbs), "reactiveInductiveIncrement": int64(r.ReactiveIndInc), "reactiveInductiveQuality": int64(r.ReactiveIndQual),
		"reactiveCapacitiveAbsolute": int64(r.ReactiveCapAbs), "reactiveCapacitiveIncrement": int64(r.ReactiveCapInc), "reactiveCapacitiveQuality": int64(r.ReactiveCapQual),
		"maxPower": int64(r.MaxPower), "maxPowerTime": at(r.MaxPowerTime), "maxPowerQuality": int64(r.MaxPowerQual),
		"excessPower": int64(r.ExcessPower), "excessPowerQuality": int64(r.ExcessPowerQual), "start": at(r.Start), "end": at(r.End)}
}

// fetch asks the meter for what these points need, unless it answered within the refresh time. since is per group
// where its time range may start (see totals); nil asks the whole lookback. The errors are per request: a point whose
// request failed reads bad.
func (c *conn) fetch(ctx context.Context, ps []*point, force bool, since map[string]int64) (map[string][]iec102.IntegratedTotals, map[*point]error) {
	failed := map[*point]error{}
	periods := map[string][]iec102.IntegratedTotals{}
	gs := c.groups(ps)
	gerr := map[string]error{}
	for id, g := range gs {
		if !force && c.fresh(id) {
			continue
		}
		p, err := c.totals(ctx, g, since[id])
		periods[id], gerr[id] = p, err
	}
	done := map[string]error{}
	for _, p := range ps {
		if p == nil {
			continue
		}
		var id string
		var do func() error
		switch p.a.kind {
		case kindTotal:
			for gid, g := range gs {
				if g.record == p.a.record && g.family == c.family(p.o) && g.oldest == p.o.oldest {
					if err := gerr[gid]; err != nil {
						failed[p] = err
					}
				}
			}
			continue
		case kindSingle:
			id, do = fmt.Sprintf("sp/%d", p.a.record), func() error { return c.singles(ctx, p.a.record) }
		case kindTime:
			id, do = "time", func() error { return c.clock(ctx) }
		case kindProduct:
			id, do = "product", func() error { return c.product(ctx) }
		case kindTariff:
			id, do = p.a.key(), func() error { return c.tariffs(ctx, p.a) }
		}
		err, asked := done[id]
		if !asked {
			if force || !c.fresh(id) {
				err = do()
			}
			done[id] = err
		}
		if err != nil {
			failed[p] = err
		}
	}
	return periods, failed
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	ps := c.points(items)
	_, failed := c.fetch(ctx, ps, false, nil)
	out := make([]*pb.Value, len(items))
	for i, p := range ps {
		r, ok := iec60870.Report{}, false
		if p != nil && failed[p] == nil {
			r, ok = c.Last(p.key)
		}
		if !ok {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, iec60870.NowMs())
			continue
		}
		out[i] = iec60870.ValueOf(items[i], r)
	}
	if c.down.Load() {
		return nil, errors.New("the meter stopped answering")
	}
	return out, nil
}

// Write sets the meter's clock (`time`, REE profile): to the time written, or the gateway's for any other value.
// Everything else a meter holds is read only.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: true}
		if err := c.write(w.GetItem(), w.GetValue()); err != nil {
			st.Ok, st.Error = false, refused(err).Error()
		}
		out[i] = st
	}
	return out, nil
}

func (c *conn) write(it *pb.Item, pv *pb.Value) error {
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	if a.kind != kindTime {
		return errors.New("what a meter holds is read only; only its clock (time) is set")
	}
	t := time.Now()
	if v, err := drv.FromValue(pv); err == nil && it.GetWireType() == pb.WireType_DATETIME {
		if at, ok := iec60870.TimeOf(v); ok {
			t = at
		}
	}
	return c.setClock(t)
}

// setClock sets the meter's clock (C_CS_TA_2, REE profile).
func (c *conn) setClock(t time.Time) error {
	if !c.cfg.ree() {
		return errors.New("setting the meter's clock is part of the REE profile")
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
	defer cancel()
	return c.session(ctx, func(ctx context.Context) error { return ree.SetTime(ctx, c.cl, iec102.TimeBOf(t, c.loc)) })
}
