// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/netprobe"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	// settle is how soon a device is asked again whose state is in the balance: not known yet, or answering again.
	settle = 5 * time.Second
	// looks is how often this computer's own ports and what it heard are read (nothing is sent for that).
	looks = 5 * time.Second
	// confirms is how often everybody on the wire is asked who has an address, to hear a second device with it.
	confirms = time.Hour
	// disputed is that where two devices have it, so that the end of it is known soon.
	disputed = 5 * time.Minute
	// keeps is how long the state of a device nobody asks for is kept: a change of the points asks for them anew.
	keeps = time.Minute
)

// key is what is asked: a ping (port 0) or a port of a device.
type key struct {
	addr netip.Addr
	port uint16
}

// check is one question asked over and over, and what its answers come to.
type check struct {
	known, on    bool
	missed, good int
	took         float64
	due          time.Time
	busy         bool
	// never: nothing may be sent to it.
	never  bool
	wanted time.Time
}

// holding is who has an address.
type holding struct {
	macs []string
	at   time.Time // when everybody was last asked
	busy bool
}

type point struct {
	id uint32
	a  address
}

// sub is one subscription: its points, and where their values go.
type sub struct {
	points []point
	report func([]*pb.Value)
}

type conn struct {
	cfg    Config
	wire   wire
	budget *netprobe.Budget
	stop   context.CancelFunc
	wg     sync.WaitGroup
	failed chan error
	wake   chan struct{}

	mu      sync.Mutex
	ports   []netprobe.Adapter
	checks  map[key]*check
	holders map[netip.Addr]*holding
	subs    map[*sub]bool
	heard   string // seen, as it was last told
}

// asks is the question a point needs answered; false: none is.
func (a address) asks() (key, bool) {
	return key{a.addr, a.port}, a.kind != kindSeen
}

// want has these points' questions asked from now on. The caller holds mu.
func (k *conn) want(points []point) {
	now := time.Now()
	for _, p := range points {
		if q, ok := p.a.asks(); ok {
			c := k.checks[q]
			if c == nil {
				c = &check{due: now}
				k.checks[q] = c
			}
			c.wanted = now
			if p.a.kind == kindHolder && k.holders[q.addr] == nil {
				k.holders[q.addr] = &holding{}
			}
		}
	}
	k.budget.SetRate(k.cfg.Network, k.cfg.pace(len(k.checks)))
	k.again()
}

// again has run look anew at what is due first.
func (k *conn) again() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// value is a point's value as it is known; nil: not yet. The caller holds mu.
func (k *conn) value(p point, now int64) *pb.Value {
	if p.a.kind == kindSeen {
		if k.heard == "" {
			return nil
		}
		return drv.ToValue(p.id, k.heard, now)
	}
	q, _ := p.a.asks()
	c := k.checks[q]
	switch {
	case c == nil:
		return nil
	case c.never || !k.cfg.Network.Contains(q.addr):
		return drv.Bad(p.id, drv.QualityBad, now)
	case p.a.kind == kindHolder:
		if h := k.holders[q.addr]; h != nil && len(h.macs) > 0 {
			return drv.ToValue(p.id, strings.Join(h.macs, ","), now)
		}
		return nil
	case !c.known:
		return nil
	case p.a.kind == kindTook:
		// One that is gone has no time, and one there without answering pings has none either.
		if !c.on || c.took == 0 {
			return drv.Bad(p.id, drv.QualityBad, now)
		}
		return drv.ToValue(p.id, c.took, now)
	default:
		return drv.ToValue(p.id, c.on, now)
	}
}

// tell reports the points for which `about` holds to who subscribed them.
func (k *conn) tell(about func(address) bool) {
	now := time.Now().UnixMilli()
	type said struct {
		report func([]*pb.Value)
		vals   []*pb.Value
	}
	var out []said
	k.mu.Lock()
	for s := range k.subs {
		var vals []*pb.Value
		for _, p := range s.points {
			if about(p.a) {
				if v := k.value(p, now); v != nil {
					vals = append(vals, v)
				}
			}
		}
		if len(vals) > 0 {
			out = append(out, said{s.report, vals})
		}
	}
	k.mu.Unlock()
	for _, s := range out {
		s.report(s.vals)
	}
}

// Subscribe reports the points as they become known and when they change. How often a device is asked is the network's
// setting, not the subscription's period.
func (k *conn) Subscribe(_ context.Context, items []*pb.Item, _ uint32, report func([]*pb.Value)) (func(), error) {
	s := &sub{report: report}
	now := time.Now().UnixMilli()
	var first []*pb.Value
	for _, it := range items {
		a, err := addressOf(it.GetAddress())
		if err != nil {
			first = append(first, drv.Bad(it.GetItemId(), drv.QualityBad, now))
			continue
		}
		s.points = append(s.points, point{it.GetItemId(), a})
	}
	k.mu.Lock()
	k.subs[s] = true
	k.want(s.points)
	for _, p := range s.points {
		if v := k.value(p, now); v != nil {
			first = append(first, v)
		}
	}
	k.mu.Unlock()
	if len(first) > 0 {
		report(first)
	}
	return func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		delete(k.subs, s)
		now := time.Now()
		for _, p := range s.points {
			if q, ok := p.a.asks(); ok && k.checks[q] != nil {
				k.checks[q].wanted = now
			}
		}
	}, nil
}

// Read gives what is known, and asks once about what is not.
func (k *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	var wg sync.WaitGroup
	for i, it := range items {
		now := time.Now().UnixMilli()
		a, err := addressOf(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
			continue
		}
		p := point{it.GetItemId(), a}
		k.mu.Lock()
		out[i] = k.value(p, now)
		k.mu.Unlock()
		if out[i] == nil {
			wg.Go(func() { out[i] = k.once(ctx, p) })
		}
	}
	wg.Wait()
	return out, ctx.Err()
}

// once answers one point by asking now.
func (k *conn) once(ctx context.Context, p point) *pb.Value {
	bad := func() *pb.Value { return drv.Bad(p.id, drv.QualityBad, time.Now().UnixMilli()) }
	q, ok := p.a.asks()
	if !ok {
		seen, err := k.seen()
		if err != nil {
			return bad()
		}
		return drv.ToValue(p.id, text(seen), time.Now().UnixMilli())
	}
	if !k.cfg.Network.Contains(q.addr) {
		return bad()
	}
	there, took, macs, err := k.ask(ctx, q, p.a.kind == kindHolder, func() {})
	now := time.Now().UnixMilli()
	switch {
	case err != nil:
		return bad()
	case p.a.kind == kindHolder && len(macs) > 0:
		return drv.ToValue(p.id, strings.Join(macs, ","), now)
	case p.a.kind == kindOnline || p.a.kind == kindOpen:
		return drv.ToValue(p.id, there, now)
	case p.a.kind == kindTook && took > 0:
		return drv.ToValue(p.id, took, now)
	}
	return bad()
}

// ask asks one question in its turn.
func (k *conn) ask(ctx context.Context, q key, holder bool, turn func()) (there bool, took float64, macs []string, err error) {
	done, err := k.budget.Take(ctx, q.addr)
	if err != nil {
		return false, 0, nil, err
	}
	turn()
	defer done()
	return k.answer(ctx, q, holder)
}

// answer is what a question gives: whether the device is there, how long its ping took (0: it answers none), and, where
// that is wanted, who has the address.
func (k *conn) answer(ctx context.Context, q key, holder bool) (there bool, took float64, macs []string, err error) {
	if q.port != 0 {
		t, err := k.wire.try(ctx, q.addr, q.port)
		return t.Answer == netprobe.Open, 0, nil, err
	}
	e, err := k.wire.echo(ctx, q.addr)
	if err != nil {
		return false, 0, nil, err
	}
	if there = e.Answer == netprobe.Replied; there {
		took = math.Max(0.1, math.Round(float64(e.Took.Microseconds())/100)/10)
		if !holder {
			return there, took, nil, nil
		}
	}
	k.mu.Lock()
	ports := k.ports
	k.mu.Unlock()
	mac, near, err := k.wire.who(ctx, ports, q.addr)
	if err != nil || !near || mac == nil {
		return there, took, nil, err
	}
	return true, took, []string{mac.String()}, nil
}

// next is the question that is due first, taken; without one, how long until there may be one.
func (k *conn) next(now time.Time) (key, *check, time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	inUse := map[key]bool{}
	for s := range k.subs {
		for _, p := range s.points {
			if q, ok := p.a.asks(); ok {
				inUse[q] = true
			}
		}
	}
	var at key
	var first *check
	for q, c := range k.checks {
		if !inUse[q] {
			if !c.busy && now.Sub(c.wanted) > keeps {
				delete(k.checks, q)
				if q.port == 0 {
					delete(k.holders, q.addr)
				}
			}
			continue
		}
		if c.busy || c.never || !k.cfg.Network.Contains(q.addr) {
			continue
		}
		if first == nil || c.due.Before(first.due) {
			at, first = q, c
		}
	}
	if first == nil {
		return at, nil, keeps
	}
	if wait := first.due.Sub(now); wait > 0 {
		return at, nil, wait
	}
	first.busy = true
	return at, first, 0
}

// run asks what is due, one question after the other in the budget's time, until ctx ends.
func (k *conn) run(ctx context.Context) {
	var asked sync.WaitGroup
	defer asked.Wait()
	// The turns are taken here, one at a time, so that what is due first is asked first.
	for ctx.Err() == nil {
		q, c, wait := k.next(time.Now())
		if c == nil {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-k.wake:
			case <-t.C:
			}
			t.Stop()
			continue
		}
		turn := make(chan struct{})
		asked.Go(func() { k.look(ctx, q, c, sync.OnceFunc(func() { close(turn) })) })
		select {
		case <-turn:
		case <-ctx.Done():
		}
	}
}

// look asks one question and takes its answer. `turn` is called once the question is on its way.
func (k *conn) look(ctx context.Context, q key, c *check, turn func()) {
	defer turn()
	k.mu.Lock()
	h := k.holders[q.addr]
	k.mu.Unlock()
	there, took, macs, err := k.ask(ctx, q, h != nil && q.port == 0, turn)
	if ctx.Err() != nil {
		return
	}
	if err != nil && !errors.As(err, new(netprobe.ErrNeverTouch)) {
		// It is this computer that cannot ask: nothing is known of the device by that.
		k.fail(err)
		return
	}
	k.mu.Lock()
	c.busy = false
	if err != nil {
		c.never = true
	} else {
		k.judge(c, there, took)
	}
	k.mu.Unlock()
	k.again()
	k.tell(func(a address) bool {
		asks, ok := a.asks()
		return ok && asks == q && a.kind != kindHolder
	})
	if h != nil && len(macs) > 0 {
		k.held(ctx, q.addr, h, macs)
	}
}

// judge counts an answer. The caller holds mu.
func (k *conn) judge(c *check, there bool, took float64) {
	now := time.Now()
	c.due = now.Add(k.cfg.every)
	if there {
		c.missed, c.took = 0, took
		if c.good++; !c.known || c.on || c.good >= k.cfg.Good {
			c.known, c.on = true, true
			return
		}
	} else {
		c.good = 0
		if c.missed++; c.known && !c.on {
			return
		}
		if c.missed >= k.cfg.Missed {
			c.known, c.on = true, false
			return
		}
		if c.known {
			return
		}
	}
	// In the balance: not known yet, or answering again.
	if soon := now.Add(settle); soon.Before(c.due) {
		c.due = soon
	}
}

// held takes who has an address. Everybody on the wire is asked when that is news, and now and then: the system keeps
// one answer, and a second device with the address is heard only so.
func (k *conn) held(ctx context.Context, addr netip.Addr, h *holding, macs []string) {
	k.mu.Lock()
	again := confirms
	if len(h.macs) > 1 {
		again = disputed
	}
	ask := !h.busy && (!slices.Contains(h.macs, macs[0]) || time.Since(h.at) >= again)
	h.busy = h.busy || ask
	k.mu.Unlock()
	if !ask {
		return
	}
	done, err := k.budget.Take(ctx, addr)
	if err == nil {
		var all []net.HardwareAddr
		all, err = k.wire.whoAll(ctx, addr)
		done()
		if len(all) > 0 {
			macs = nil
			for _, m := range all {
				macs = append(macs, m.String())
			}
			slices.Sort(macs)
		}
	}
	k.mu.Lock()
	h.busy = false
	if err == nil || ctx.Err() == nil {
		h.macs, h.at = macs, time.Now()
	}
	k.mu.Unlock()
	k.tell(func(a address) bool { return a.kind == kindHolder && a.addr == addr })
}

func text(seen []Device) string {
	b, _ := json.Marshal(seen)
	return string(b)
}

// listen reads this computer's own ports and what it heard: nothing is sent. A cable that is out ends the connection.
func (k *conn) listen(ctx context.Context) {
	t := time.NewTicker(looks)
	defer t.Stop()
	for {
		if err := k.there(); err != nil {
			k.fail(err)
			return
		}
		if seen, err := k.seen(); err == nil {
			now := text(seen)
			k.mu.Lock()
			news := now != k.heard
			k.heard = now
			k.mu.Unlock()
			if news {
				k.tell(func(a address) bool { return a.kind == kindSeen })
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (k *conn) fail(err error) {
	select {
	case k.failed <- err:
	default:
	}
}
