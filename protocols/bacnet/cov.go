// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/service"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// defaultCovLifetime: how long a COV subscription lasts on the device when the connection sets none; the gateway
// renews it at half of that.
const defaultCovLifetime = 300

// heartbeat: how often a subscription with nothing to poll reads one of its points, so a device that has gone is
// found before its subscriptions would lapse.
const heartbeat = 10 * time.Second

// watched is one point of a subscription.
type watched struct {
	it *pb.Item
	p  point
}

// Subscribe reports the points' changes: by change-of-value subscriptions where the device keeps them (one
// SubscribeCOVPropertyMultiple, or SubscribeCOV per object and SubscribeCOVProperty per property), each renewed at
// half its lifetime; the device's event and audit notifications for @events and @audit; and by reading every periodMs
// the rest (another property, an array element, a log, a service, a refused subscription, a point or connection set
// to poll). Every point is read once at the start; a backfilled trend log reports every record since the last one it
// reported, each at its own time, at the start and at each poll.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	sctx, cancel := context.WithCancel(ctx)
	period := time.Duration(max(periodMs, 100)) * time.Millisecond
	s := &covRun{ctx: sctx, c: c, report: report, byKey: map[string][]watched{}, period: period}
	var cov, poll, backfill []watched
	var read []*pb.Item
	for _, it := range items {
		p, err := parse(it)
		if err != nil {
			report([]*pb.Value{drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())})
			continue
		}
		w := watched{it, p}
		if !p.backfill {
			read = append(read, it)
		}
		switch {
		case p.backfill:
			backfill = append(backfill, w)
		case pushed(p):
			s.byKey[p.key()] = append(s.byKey[p.key()], w)
		case c.covable(w):
			cov = append(cov, w)
		default:
			poll = append(poll, w)
		}
	}
	first, err := c.Read(sctx, read)
	if err == nil {
		var more []*pb.Value
		more, err = s.backfill(sctx, backfill)
		first = append(first, more...)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	report(first)
	stopListen := c.listen(s.notified)
	refusedCOV, err := s.subscribe(sctx, cov)
	if err != nil {
		stopListen()
		s.close()
		cancel()
		return nil, err
	}
	poll = append(poll, refusedCOV...)
	s.cov = without(cov, refusedCOV)
	c.mu.Lock()
	c.runs[s] = struct{}{}
	c.mu.Unlock()
	go s.poll(sctx, poll, backfill, cov, period)
	return func() {
		c.mu.Lock()
		delete(c.runs, s)
		c.mu.Unlock()
		cancel()
		stopListen()
		s.close()
	}, nil
}

// covable: a point the device reports by change of value — an object's present value or status flags (the values
// every COV-capable device reports, clause 13.1), or another whole property whose tag asks for it (subscribe cov, or a
// COV increment of its own) — with neither it nor its connection set to poll.
func (c *conn) covable(w watched) bool {
	o, _ := optionsOf(w.it)
	if o.Subscribe == "poll" || ((o.Subscribe == "" || o.Subscribe == "connection") && c.cfg.Subscribe == "poll") {
		return false
	}
	if !w.p.plain() || w.p.prop.ArrayIndex != nil {
		return false
	}
	id := w.p.prop.Identifier
	return id == gobacnet.PropertyPresentValue || id == gobacnet.PropertyStatusFlags || o.Subscribe == "cov" || o.CovIncrement != nil
}

// covRun is one Subscribe call's subscriptions and pollers.
type covRun struct {
	ctx    context.Context
	c      *conn
	report func([]*pb.Value)
	period time.Duration // the subscription's: the points no COV subscription reports are read this often
	mu     sync.Mutex
	subs   []client.Subscription
	// byKey: the points each notified property (or @events / @audit point) reports to, by point key.
	byKey map[string][]watched
	// cov: the points the device took COV subscriptions for, made again when it restarts; remaking: that is under
	// way; readRefused stops reading the points it refused when they were made again.
	cov         []watched
	remaking    bool
	readRefused context.CancelFunc
}

func (s *covRun) lifetime() uint32 {
	if s.c.cfg.CovLifetimeS > 0 {
		return uint32(s.c.cfg.CovLifetimeS)
	}
	return defaultCovLifetime
}

// subscribe makes the COV subscriptions: one SubscribeCOVPropertyMultiple for them all when the device offers it,
// else one SubscribeCOV per object for its present value and status flags and one SubscribeCOVProperty per other
// property (or a point with its own COV increment). The points of a subscription the device refuses come back, to be
// polled.
func (s *covRun) subscribe(ctx context.Context, cov []watched) ([]watched, error) {
	if len(cov) == 0 {
		return nil, nil
	}
	if ok, err := s.subscribeMultiple(ctx, cov); ok || err != nil {
		return nil, err
	}
	return s.subscribeEach(ctx, cov)
}

// covMultipleService: bit 41 of protocol-services-supported, SubscribeCOVPropertyMultiple (ASHRAE 135 clause 21).
const covMultipleService = 41

// offersCOVMultiple: the device says it executes SubscribeCOVPropertyMultiple (asked once a connection).
func (c *conn) offersCOVMultiple(ctx context.Context) bool {
	if c.noCOVMultiple.Load() {
		return false
	}
	v, err := c.cl.ReadProperty(ctx, c.target, c.device(), gobacnet.PropertyReference{Identifier: gobacnet.PropertyProtocolServicesSupported})
	bits := bitsOf(v.BitString)
	if err != nil || v.Kind != gobacnet.ValueBitString || len(bits) <= covMultipleService || !bits[covMultipleService] {
		c.noCOVMultiple.Store(true)
		return false
	}
	return true
}

// subscribeMultiple subscribes every point in one SubscribeCOVPropertyMultiple; false when the device does not take
// it (it is then subscribed object by object).
func (s *covRun) subscribeMultiple(ctx context.Context, cov []watched) (bool, error) {
	if !s.c.offersCOVMultiple(ctx) {
		return false, nil
	}
	var specs []service.COVMultipleSubscription
	at := map[gobacnet.ObjectIdentifier]int{}
	seen := map[string]bool{}
	for _, w := range cov {
		if seen[w.p.key()] {
			continue
		}
		seen[w.p.key()] = true
		ref := service.COVPropertyReference{Property: w.p.prop}
		if o, _ := optionsOf(w.it); o.CovIncrement != nil {
			inc := float32(*o.CovIncrement)
			ref.COVIncrement = &inc
		}
		i, ok := at[w.p.object]
		if !ok {
			i = len(specs)
			at[w.p.object] = i
			specs = append(specs, service.COVMultipleSubscription{Object: w.p.object})
		}
		specs[i].Properties = append(specs[i].Properties, ref)
	}
	sub, err := s.c.cl.SubscribeCOVMultiple(ctx, s.c.target, specs, client.COVMultipleOptions{COVOptions: s.options()})
	if err != nil {
		if refused(err) {
			s.c.noCOVMultiple.Store(true)
			return false, nil
		}
		return false, err
	}
	s.watch(sub, cov)
	return true, nil
}

func (s *covRun) options() client.COVOptions {
	return client.COVOptions{Lifetime: s.lifetime(), IssueConfirmed: s.c.cfg.CovConfirmed, BufferSize: 64}
}

// watch hands a subscription's notifications to its points.
func (s *covRun) watch(sub client.Subscription, ws []watched) {
	s.mu.Lock()
	s.subs = append(s.subs, sub)
	for _, w := range ws {
		s.byKey[w.p.key()] = append(s.byKey[w.p.key()], w)
	}
	s.mu.Unlock()
	go s.deliver(s.ctx, sub, ws)
}

// subscribeEach subscribes object by object, and property by property.
func (s *covRun) subscribeEach(ctx context.Context, cov []watched) ([]watched, error) {
	type group struct {
		object gobacnet.ObjectIdentifier
		prop   *gobacnet.PropertyReference // nil: the object's SubscribeCOV
		incr   *float32
		points []watched
	}
	var order []string
	groups := map[string]*group{}
	for _, w := range cov {
		o, _ := optionsOf(w.it)
		id := w.p.prop.Identifier
		var g group
		switch {
		case o.CovIncrement != nil:
			inc := float32(*o.CovIncrement)
			g = group{object: w.p.object, prop: &w.p.prop, incr: &inc}
		case id == gobacnet.PropertyPresentValue || id == gobacnet.PropertyStatusFlags:
			g = group{object: w.p.object}
		default:
			g = group{object: w.p.object, prop: &w.p.prop}
		}
		k := fmt.Sprintf("%v/%v/%v", g.object, g.prop != nil, w.p.key())
		if g.prop == nil {
			k = fmt.Sprintf("%v/object", g.object)
		}
		if groups[k] == nil {
			gg := g
			groups[k] = &gg
			order = append(order, k)
		}
		groups[k].points = append(groups[k].points, w)
	}
	opts := s.options()
	var refusedPts []watched
	for _, k := range order {
		g := groups[k]
		var sub client.Subscription
		var err error
		if g.prop == nil {
			sub, err = s.c.cl.SubscribeCOV(ctx, s.c.target, g.object, opts)
		} else {
			sub, err = s.c.cl.SubscribeCOVProperty(ctx, s.c.target, g.object, *g.prop, opts, g.incr)
		}
		if err != nil {
			if refused(err) {
				refusedPts = append(refusedPts, g.points...)
				continue
			}
			return nil, err
		}
		s.watch(sub, g.points)
	}
	return refusedPts, nil
}

// deliver hands a subscription's notifications to its points. A renewal the device does not answer fails the
// connection; one it refuses leaves the device sending nothing, so the subscription's points are read every period
// until a renewal is taken again (the library renews at half the lifetime), then once more.
func (s *covRun) deliver(ctx context.Context, sub client.Subscription, ws []watched) {
	var stopReading context.CancelFunc
	defer func() {
		if stopReading != nil {
			stopReading()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.Events():
			if !ok {
				return
			}
			switch {
			case ev.Notification != nil:
				s.notification(ev.Notification.MonitoredObject, ev.Notification.Values)
			case ev.Multiple != nil:
				for _, o := range ev.Multiple.Objects {
					vals := make([]service.PropertyValue, len(o.Values))
					for i, v := range o.Values {
						vals[i] = service.PropertyValue{Property: v.Property, Value: v.Value}
					}
					s.notification(o.Object, vals)
				}
			case ev.State == client.SubscriptionDegraded && ev.Err != nil && linkError(ev.Err):
				s.c.fail(fmt.Errorf("the device did not answer a COV renewal: %w", ev.Err))
			case ev.State == client.SubscriptionDegraded && ev.Err != nil:
				if stopReading == nil {
					rctx, cancel := context.WithCancel(ctx)
					stopReading = cancel
					go s.readEvery(rctx, ws)
				}
			case ev.State == client.SubscriptionActive && stopReading != nil:
				stopReading()
				stopReading = nil
				s.readOnce(ctx, ws)
			}
		}
	}
}

// readEvery reads the points every period, the first time at once, until ctx ends.
func (s *covRun) readEvery(ctx context.Context, ws []watched) {
	t := time.NewTicker(s.period)
	defer t.Stop()
	for s.readOnce(ctx, ws) {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// readOnce reads the points and reports them; false when the device did not answer (the connection fails).
func (s *covRun) readOnce(ctx context.Context, ws []watched) bool {
	items := make([]*pb.Item, len(ws))
	for i, w := range ws {
		items[i] = w.it
	}
	vals, err := s.c.Read(ctx, items)
	if err != nil {
		if ctx.Err() == nil {
			s.c.fail(err)
		}
		return false
	}
	s.report(vals)
	return true
}

// notification reports an object's notified values to the points that watch them.
func (s *covRun) notification(obj gobacnet.ObjectIdentifier, values []service.PropertyValue) {
	now := time.Now().UnixMilli()
	var out []*pb.Value
	s.mu.Lock()
	for _, pv := range values {
		key := point{object: obj, prop: gobacnet.PropertyReference{Identifier: pv.Property.Identifier}}.key()
		for _, w := range s.byKey[key] {
			out = append(out, s.c.valueOf(w.it, w.p, result{v: pv.Value}, now))
		}
	}
	s.mu.Unlock()
	if len(out) > 0 {
		s.report(out)
	}
}

// pushed: a point the device's own requests report (an event or audit notification, a Who-Am-I), not a read.
func pushed(p point) bool {
	return p.service == "events" || p.service == "audit" || p.service == "who-am-i"
}

// notified reports an event or audit notification, or the Who-Am-I list, to the @events / @audit points it belongs to.
func (s *covRun) notified(key string, x any) {
	s.mu.Lock()
	ws := s.byKey[key]
	s.mu.Unlock()
	if len(ws) == 0 {
		return
	}
	now := time.Now().UnixMilli()
	out := make([]*pb.Value, 0, len(ws))
	for _, w := range ws {
		if pushed(w.p) {
			out = append(out, drv.ToValue(w.it.GetItemId(), x, now))
		}
	}
	if len(out) > 0 {
		s.report(out)
	}
}

// poll reads the polled points every period; with none, it reads one subscribed point every heartbeat, so a device
// that has gone fails the connection.
func (s *covRun) poll(ctx context.Context, poll, backfill, cov []watched, period time.Duration) {
	items := make([]*pb.Item, len(poll))
	for i, w := range poll {
		items[i] = w.it
	}
	if len(items) == 0 && len(backfill) == 0 {
		if len(cov) == 0 {
			return
		}
		items, period = []*pb.Item{cov[0].it}, heartbeat
	}
	// Planned once for the subscription; each request's values are reported as it answers, not when every polled
	// point has been read.
	plan := s.c.Plan(items).(*readPlan)
	var part func([]*pb.Value)
	if len(poll) > 0 {
		part = s.report
	}
	tick := time.NewTicker(period)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var err error
		if len(items) > 0 {
			_, err = plan.ReadParts(ctx, part)
		}
		if err == nil {
			var more []*pb.Value
			if more, err = s.backfill(ctx, backfill); err == nil && len(more) > 0 {
				s.report(more)
			}
		}
		if err != nil {
			if ctx.Err() == nil {
				s.c.fail(err)
			}
			return
		}
	}
}

// backfill reads the backfilled trend logs: each record since the last one reported.
func (s *covRun) backfill(ctx context.Context, ws []watched) ([]*pb.Value, error) {
	var out []*pb.Value
	for _, w := range ws {
		vals, err := s.c.backfill(ctx, w.p, w.it)
		if err != nil {
			return nil, err
		}
		out = append(out, vals...)
	}
	return out, nil
}

// restarted: the device restarted (its restart notification, clause 19.3) and forgot the COV subscriptions, which the
// renewal at half their lifetime would make again only then. They are made again now: the old ones cancelled (the
// device answers for what it no longer has), the points' new subscriptions taken, and the points read once. The
// points the device refuses now are read every period, as at the start.
func (s *covRun) restarted() {
	s.mu.Lock()
	if s.remaking || s.ctx.Err() != nil || len(s.cov) == 0 {
		s.mu.Unlock()
		return
	}
	s.remaking = true
	old := s.subs
	s.subs = nil
	for _, w := range s.cov {
		k := w.p.key()
		s.byKey[k] = without(s.byKey[k], []watched{w})
		if len(s.byKey[k]) == 0 {
			delete(s.byKey, k)
		}
	}
	if s.readRefused != nil {
		s.readRefused()
		s.readRefused = nil
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.remaking = false
		s.mu.Unlock()
	}()
	for _, sub := range old {
		go func() { _ = sub.Close() }()
	}
	refused, err := s.subscribe(s.ctx, s.cov)
	if err != nil {
		if s.ctx.Err() == nil {
			s.c.fail(err)
		}
		return
	}
	if len(refused) > 0 {
		rctx, cancel := context.WithCancel(s.ctx)
		s.mu.Lock()
		s.readRefused = cancel
		s.mu.Unlock()
		go s.readEvery(rctx, refused)
	}
	s.readOnce(s.ctx, without(s.cov, refused))
}

// without: ws less the points of drop (by item).
func without(ws, drop []watched) []watched {
	if len(drop) == 0 {
		return ws
	}
	out := make([]watched, 0, len(ws))
	for _, w := range ws {
		keep := true
		for _, d := range drop {
			if w.it == d.it {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, w)
		}
	}
	return out
}

// close cancels the subscriptions on the device.
func (s *covRun) close() {
	s.mu.Lock()
	subs := s.subs
	s.subs = nil
	s.mu.Unlock()
	for _, sub := range subs {
		_ = sub.Close()
	}
}

// outboundIP is the local address the system routes to addr from.
func outboundIP(addr netip.AddrPort) (netip.Addr, error) {
	u, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(addr))
	if err != nil {
		return netip.Addr{}, err
	}
	defer func() { _ = u.Close() }()
	return u.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}
