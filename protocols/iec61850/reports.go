// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Reports are the native subscription: a subscribed point whose data object is a member of a report control block's
// data set is reported by that block (enabled with the connection's trigger options, integrity period and buffer time,
// a general interrogation at the start and after any loss); the others are read at the scan rate.

// rcb is a report control block enabled for the connection's subscriptions.
type rcb struct {
	ld, item string // logical device and MMS item (LLN0$BR$brcb01)
	info     *iec.ReportControlBlock
	members  []iec.DataSetMember
	sub      *iec.ReportSubscription
	stop     chan struct{}
	first    chan struct{} // closed at the block's first report
	once     sync.Once
}

// listener is one Subscribe call: its points and where the reports deliver them.
type listener struct {
	items  map[uint32]*pb.Item
	plans  map[uint32]coverage // the points reports carry
	report func([]*pb.Value)
}

// coverage: which block's member carries a point, and the path from the member's value down to it.
type coverage struct {
	rcb    string
	member int
	path   []string
}

type reporter struct {
	c *conn
	// life is the connection's: the blocks' report subscriptions live as long as it (go-iec61850 closes a
	// subscription when the context it was made with ends), not as long as the Subscribe that enabled them
	life      context.Context
	end       context.CancelFunc
	mu        sync.Mutex
	rcbs      map[string]*rcb // by ld/item
	listeners map[int]*listener
	next      int
	closed    bool
}

func newReporter(c *conn) *reporter {
	life, end := context.WithCancel(context.Background())
	return &reporter{c: c, life: life, end: end, rcbs: map[string]*rcb{}, listeners: map[int]*listener{}}
}

// lastEntry keeps each buffered block's last entry, so a connection made again resumes from it (in this process).
var lastEntry sync.Map // host/ld/item → []byte

func (r *reporter) close() {
	r.mu.Lock()
	r.closed = true
	rcbs := r.rcbs
	r.rcbs = map[string]*rcb{}
	r.mu.Unlock()
	for _, b := range rcbs {
		close(b.stop)
		_ = b.sub.Close()
	}
	r.end()
}

// Subscribe reports the points the server's report control blocks carry and reads the rest at the period.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	l := &listener{items: map[uint32]*pb.Item{}, plans: map[uint32]coverage{}, report: report}
	for _, it := range items {
		l.items[it.GetItemId()] = it
	}
	var polled []*pb.Item
	if c.cfg.Reports == "off" {
		polled = items
	} else {
		var err error
		polled, err = c.reports.cover(ctx, l, items)
		if err != nil {
			if c.lost(err) {
				return nil, err
			}
			polled = items
		}
	}
	r := c.reports
	r.mu.Lock()
	id := r.next
	r.next++
	r.listeners[id] = l
	r.mu.Unlock()
	pctx, cancel := context.WithCancel(ctx)
	if len(polled) > 0 {
		go c.poll(pctx, polled, periodMs, report)
	}
	if len(l.plans) > 0 {
		go c.giAll(pctx) // the values reports carry, at once
	}
	return func() {
		cancel()
		r.mu.Lock()
		delete(r.listeners, id)
		r.mu.Unlock()
	}, nil
}

// poll reads points no report carries, at the period.
func (c *conn) poll(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) {
	period := time.Duration(max(periodMs, 100)) * time.Millisecond
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, max(period*3, c.cfg.timeout()))
		vals, err := c.Read(rctx, items)
		cancel()
		if err == nil {
			report(vals)
		} else if ctx.Err() == nil {
			report(allBad(items, drv.QualityNotConnected))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func allBad(items []*pb.Item, q uint32) []*pb.Value {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		out[i] = drv.Bad(it.GetItemId(), q, nowMs())
	}
	return out
}

// giAll asks every enabled block for a general interrogation (when the connection's triggers include it).
func (c *conn) giAll(ctx context.Context) {
	if !on(c.cfg.TrgGI, true) {
		return
	}
	c.reports.mu.Lock()
	var list []*rcb
	for _, b := range c.reports.rcbs {
		list = append(list, b)
	}
	c.reports.mu.Unlock()
	for _, b := range list {
		gctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
		_ = c.cl.TriggerGI(gctx, b.ld, b.item)
		cancel()
	}
}

// target: what a point's report must carry (a control's status attribute), or false when reports cannot carry it.
func (c *conn) target(ctx context.Context, it *pb.Item) (iec.Ref, bool) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return iec.Ref{}, false
	}
	switch a.kind {
	case kindData:
		return a.ref, true
	case kindControl:
		st, err := c.statusRef(ctx, a.ref)
		return st, err == nil
	}
	return iec.Ref{}, false
}

// covers: the path below the member's value to the reference, when the member holds it.
func covers(m iec.Ref, r iec.Ref) ([]string, bool) {
	if m.LD != r.LD || m.LN != r.LN || m.FC != r.FC || len(m.Path) > len(r.Path) {
		return nil, false
	}
	for i := range m.Path {
		if m.Path[i] != r.Path[i] {
			return nil, false
		}
	}
	return r.Path[len(m.Path):], true
}

// cover enables the blocks whose data sets hold the points (those already enabled first, then the preferred kind, the
// block carrying the most points first) and returns the points none carries.
func (r *reporter) cover(ctx context.Context, l *listener, items []*pb.Item) ([]*pb.Item, error) {
	c := r.c
	targets := map[uint32]iec.Ref{}
	lds := map[string]bool{}
	var polled []*pb.Item
	for _, it := range items {
		ref, ok := c.target(ctx, it)
		if !ok {
			polled = append(polled, it)
			continue
		}
		targets[it.GetItemId()] = ref
		lds[ref.LD] = true
	}
	if len(targets) == 0 {
		return polled, nil
	}
	r.mu.Lock()
	enabled := map[string]*rcb{}
	for k, b := range r.rcbs {
		enabled[k] = b
	}
	r.mu.Unlock()
	// The candidate blocks of the points' logical devices, with their data sets.
	type cand struct {
		key  string
		b    *rcb
		live bool
	}
	var cands []cand
	for k, b := range enabled {
		cands = append(cands, cand{k, b, true})
	}
	for ld := range lds {
		names, err := c.cl.ListReports(ctx, ld)
		if err != nil {
			if c.lost(err) {
				return nil, err
			}
			continue
		}
		for _, item := range names {
			k := ld + "/" + item
			if enabled[k] != nil {
				continue
			}
			info, err := c.cl.GetReportControlBlock(ctx, ld, item)
			if err != nil || info.DatSet == "" || info.RptEna || (info.Type == iec.RCBUnbuffered && info.Resv) {
				continue // unreadable, without a data set, or in another client's use
			}
			dsLD, dsName, ok := c.dataSetName(info.DatSet, ld)
			if !ok {
				continue
			}
			ds, err := c.cl.GetDataSet(ctx, dsLD, dsName)
			if err != nil {
				continue
			}
			cands = append(cands, cand{k, &rcb{ld: ld, item: item, info: info, members: ds.Members}, false})
		}
	}
	prefer := iec.RCBBuffered
	if c.cfg.ReportPrefer == "unbuffered" {
		prefer = iec.RCBUnbuffered
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].live != cands[j].live {
			return cands[i].live
		}
		pi, pj := cands[i].b.info.Type == prefer, cands[j].b.info.Type == prefer
		if pi != pj {
			return pi
		}
		return cands[i].key < cands[j].key
	})
	left := maps(targets)
	for len(left) > 0 {
		best, bestN := -1, 0
		for i, cd := range cands {
			n := 0
			for _, ref := range left {
				for _, m := range cd.b.members {
					if _, ok := covers(m.Ref, ref); ok {
						n++
						break
					}
				}
			}
			if n > bestN || (n == bestN && n > 0 && best >= 0 && cd.live && !cands[best].live) {
				best, bestN = i, n
			}
		}
		if best < 0 {
			break
		}
		cd := cands[best]
		cands = slices.Delete(cands, best, best+1)
		if !cd.live {
			if err := r.enable(ctx, cd.key, cd.b); err != nil {
				if c.lost(err) {
					return nil, err
				}
				continue
			}
		}
		for id, ref := range left {
			for mi, m := range cd.b.members {
				if path, ok := covers(m.Ref, ref); ok {
					l.plans[id] = coverage{rcb: cd.key, member: mi, path: path}
					delete(left, id)
					break
				}
			}
		}
	}
	for id := range left {
		polled = append(polled, l.items[id])
	}
	return polled, nil
}

func maps(m map[uint32]iec.Ref) map[uint32]iec.Ref {
	out := make(map[uint32]iec.Ref, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// dataSetName: a block's DatSet ("IEDLD1/LLN0$ds1") as the logical device and data set name the client asks for.
func (c *conn) dataSetName(datSet, ld string) (string, string, bool) {
	if strings.HasPrefix(datSet, "@") {
		return ld, datSet, true
	}
	dom, name, ok := strings.Cut(datSet, "/")
	if !ok || name == "" {
		return "", "", false
	}
	if p := strings.TrimSpace(c.cfg.IEDName); p != "" {
		dom = strings.TrimPrefix(dom, p)
	}
	return dom, name, true
}

// enable configures a block (triggers, integrity period, buffer time, optional fields; refused writes leave the
// block's own) and enables it, a buffered one from the last entry this gateway received of it.
func (r *reporter) enable(ctx context.Context, key string, b *rcb) error {
	c := r.c
	trg := iec.TrgOps(0)
	if on(c.cfg.TrgDchg, true) {
		trg |= iec.TrgOpDataChanged
	}
	if on(c.cfg.TrgQchg, true) {
		trg |= iec.TrgOpQualityChanged
	}
	if c.cfg.TrgDupd {
		trg |= iec.TrgOpDataUpdate
	}
	if c.cfg.TrgIntegrity {
		trg |= iec.TrgOpIntegrity
	}
	if on(c.cfg.TrgGI, true) {
		trg |= iec.TrgOpGI
	}
	opt := b.info.OptFlds | iec.OptFldSeqNum | iec.OptFldTimeStamp | iec.OptFldReasonCode | iec.OptFldDataSet | iec.OptFldConfRev
	if b.info.Type == iec.RCBBuffered {
		opt |= iec.OptFldEntryID | iec.OptFldBufOvfl
	}
	set := func(u iec.RCBUpdate) { _ = c.cl.SetReportControlBlock(ctx, b.ld, b.item, u) }
	set(iec.RCBUpdate{Fields: iec.RCBFieldTrgOps, TrgOps: trg})
	set(iec.RCBUpdate{Fields: iec.RCBFieldOptFlds, OptFlds: opt})
	if c.cfg.IntegrityMs > 0 {
		set(iec.RCBUpdate{Fields: iec.RCBFieldIntgPd, IntgPd: uint32(c.cfg.IntegrityMs)})
	}
	if c.cfg.BufferTimeMs > 0 {
		set(iec.RCBUpdate{Fields: iec.RCBFieldBufTm, BufTm: uint32(c.cfg.BufferTimeMs)})
	}
	resumeKey := c.cfg.addr() + "/" + key
	if b.info.Type == iec.RCBBuffered && on(c.cfg.ResumeBuffer, true) {
		if e, ok := lastEntry.Load(resumeKey); ok {
			set(iec.RCBUpdate{Fields: iec.RCBFieldEntryID, EntryID: e.([]byte)})
		}
	}
	if info, err := c.cl.GetReportControlBlock(ctx, b.ld, b.item); err == nil {
		b.info = info
	}
	// The subscription lives as long as the connection (the block serves every Subscribe that plans on it, after the
	// one that enabled it has ended), and its set-up as long as the caller waits.
	life, end := context.WithCancel(r.life)
	gaveUp := context.AfterFunc(ctx, end)
	sub, err := c.cl.SubscribeReport(life, b.info.RptID, iec.SubscribeReportOptions{
		QueueSize: 1024, OverflowPolicy: iec.OverflowDropOldest, AutoEnable: true,
		ReserveURCB: b.info.Type == iec.RCBUnbuffered && on(c.cfg.ReserveURCB, true), LD: b.ld, RCBItemID: b.item,
	})
	if !gaveUp() && err == nil {
		err = ctx.Err() // the caller gave up meanwhile: the subscription is closed
		_ = sub.Close()
	}
	if err != nil {
		end()
		return err
	}
	b.sub, b.stop, b.first = sub, make(chan struct{}), make(chan struct{})
	go r.run(key, b, resumeKey)
	// A block that answers no general interrogation sends nothing the gateway can count on: it is given up for the
	// next block or the poll.
	if on(c.cfg.TrgGI, true) {
		if err := c.cl.TriggerGI(ctx, b.ld, b.item); err != nil {
			_ = sub.Close()
			return fmt.Errorf("general interrogation of %s: %w", key, err)
		}
		select {
		case <-b.first:
		case <-time.After(c.cfg.timeout()):
			_ = sub.Close()
			return fmt.Errorf("%s sent no report for a general interrogation", key)
		case <-ctx.Done():
			_ = sub.Close()
			return ctx.Err()
		}
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = sub.Close()
		return errors.New("the connection is closed")
	}
	r.rcbs[key] = b
	r.mu.Unlock()
	return nil
}

// run hands a block's reports to the subscriptions whose points it carries; a lost report asks for a general
// interrogation (the values are whole again after it).
func (r *reporter) run(key string, b *rcb, resumeKey string) {
	c := r.c
	for ri := range b.sub.Reports() {
		b.once.Do(func() { close(b.first) })
		if len(ri.EntryID) > 0 {
			lastEntry.Store(resumeKey, slices.Clone(ri.EntryID))
		}
		if ri.LostBefore > 0 || ri.ClientLostBefore > 0 || ri.BufOvfl {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
				defer cancel()
				_ = c.cl.TriggerGI(ctx, b.ld, b.item)
			}()
		}
		r.deliver(key, b, ri)
	}
	// the subscription ended without the connection (the block disabled or taken on the server): the next Subscribe
	// enables a block again instead of planning on this one
	r.mu.Lock()
	if r.rcbs[key] == b {
		delete(r.rcbs, key)
	}
	r.mu.Unlock()
}

// deliver maps a report's members to the points they carry, with the members' quality and time (a member that is a
// whole data object carries both; else the data set's q and t members of the same data object).
func (r *reporter) deliver(key string, b *rcb, ri *iec.ReportIndication) {
	c := r.c
	vals := map[int]*mms.Value{}
	vi := 0
	for mi, inc := range ri.Inclusion {
		if !inc {
			continue
		}
		if vi < len(ri.Values) && mi < len(b.members) {
			vals[mi] = ri.Values[vi].MMS()
		}
		vi++
	}
	// Each included data object's quality and time members (FCDA q and t).
	sibling := func(m iec.Ref, name string) *mms.Value {
		if len(m.Path) < 1 {
			return nil
		}
		for mi, other := range b.members {
			if other.Ref.LD == m.LD && other.Ref.LN == m.LN && other.Ref.FC == m.FC && len(other.Ref.Path) == 2 &&
				other.Ref.Path[0] == m.Path[0] && other.Ref.Path[1] == name {
				return vals[mi]
			}
		}
		return nil
	}
	r.mu.Lock()
	ls := make([]*listener, 0, len(r.listeners))
	for _, l := range r.listeners {
		ls = append(ls, l)
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
	defer cancel()
	for _, l := range ls {
		var out []*pb.Value
		for id, cv := range l.plans {
			if cv.rcb != key {
				continue
			}
			v, ok := vals[cv.member]
			if !ok {
				continue
			}
			m := b.members[cv.member].Ref
			ts, _ := c.typeOf(ctx, m)
			it := l.items[id]
			val, vt, q, t, err := within(v, ts, cv.path)
			if err != nil {
				out = append(out, drv.Bad(id, drv.QualityBad, nowMs()))
				continue
			}
			name := m.Path[len(m.Path)-1]
			if len(cv.path) > 0 {
				name = cv.path[len(cv.path)-1]
			}
			qual := uint32(drv.QualityGood)
			at := ri.Timestamp
			if on(c.cfg.PointQuality, true) {
				if q == nil && name != "q" {
					if sv := sibling(m, "q"); sv != nil {
						if qq, err := iec.DecodeQuality(sv); err == nil {
							q = &qq
						}
					}
				}
				if t == nil && name != "t" {
					if sv := sibling(m, "t"); sv != nil {
						if tt, err := iec.DecodeTimestamp(sv); err == nil {
							t = &tt
						}
					}
				}
				if q != nil && name != "q" {
					qual = quality(*q)
				}
				if t != nil && name != "t" && !t.IsZero() {
					at = t.Time
				}
			}
			out = append(out, pointValue(it, goValue(val, vt, name), qual, at))
		}
		if len(out) > 0 {
			l.report(out)
		}
	}
}
