// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gosnmp/gosnmp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Points of a switch that are worked out from its objects:
//
//	port/<ifIndex>/up      whether the port has a link
//	port/<ifIndex>/in      what comes in there now, in bits a second (out: what goes out)
//	port/<ifIndex>/errors  the packets the port could not take or send, counted by the agent
//	cabling                all the switch knows of its cables, as text (Switch)
//	traffic                every port's in, out and errors at once, as text ({"3":[1200,800,0]})
const (
	pointCabling = "cabling"
	pointTraffic = "traffic"

	ifInOctets    = ifEntry + ".10"
	ifInErrors    = ifEntry + ".14"
	ifOutOctets   = ifEntry + ".16"
	ifOutErrors   = ifEntry + ".20"
	ifHCInOctets  = ifXEntry + ".6"
	ifHCOutOctets = ifXEntry + ".10"
)

var portForm = regexp.MustCompile(`^port/([1-9][0-9]{0,9})/(up|in|out|errors)$`)

type portPoint struct {
	n    int
	what string
}

func portAddress(address string) (portPoint, bool) {
	m := portForm.FindStringSubmatch(strings.TrimSpace(address))
	if m == nil {
		return portPoint{}, false
	}
	n, err := strconv.ParseInt(m[1], 10, 32)
	return portPoint{int(n), m[2]}, err == nil
}

func (p portPoint) wireType() pb.WireType {
	switch p.what {
	case "up":
		return pb.WireType_BOOL
	case "errors":
		return pb.WireType_UINT64
	}
	return pb.WireType_FLOAT64
}

// objects are what is asked for a port's point: of a pair, the 64-bit counter counts where the agent has one.
func (p portPoint) objects(v1 bool) []string {
	at := func(columns ...string) []string {
		for i := range columns {
			columns[i] += "." + strconv.Itoa(p.n)
		}
		return columns
	}
	switch {
	case p.what == "up":
		return at(ifOperStatus)
	case p.what == "errors":
		return at(ifInErrors, ifOutErrors)
	case p.what == "in" && v1:
		return at(ifInOctets)
	case p.what == "in":
		return at(ifHCInOctets, ifInOctets)
	case v1:
		return at(ifOutOctets)
	}
	return at(ifHCOutOctets, ifOutOctets)
}

func portPointValid(it *pb.Item) (string, bool, error) {
	a := strings.TrimSpace(it.GetAddress())
	if a == pointCabling || a == pointTraffic {
		if it.GetWireType() != pb.WireType_STRING {
			return "", true, fmt.Errorf("%s is read as text", a)
		}
		return a, true, nil
	}
	p, ok := portAddress(a)
	if !ok {
		if strings.HasPrefix(a, "port/") {
			return "", true, fmt.Errorf("%q: a port's point is port/<ifIndex>/up, in, out or errors", a)
		}
		return "", false, nil
	}
	if want := p.wireType(); it.GetWireType() != want && (want == pb.WireType_BOOL || it.GetWireType() == pb.WireType_BOOL || it.GetWireType() == pb.WireType_STRING) {
		return "", true, fmt.Errorf("port/<ifIndex>/%s is read as %s, not %s", p.what, strings.ToLower(want.String()), strings.ToLower(it.GetWireType().String()))
	}
	return a, true, nil
}

// ── counters ──

// counted is a counter as it was last read, and what went by a second then.
type counted struct {
	at   time.Time
	n    uint64
	rate float64
	ok   bool
}

// meter turns counters into what goes by now.
type meter struct {
	mu   sync.Mutex
	last map[string]counted
}

// atLeast: a rate over less time than this says little, so the last one stands.
const atLeast = 900 * time.Millisecond

// rate is how many a second went by since the counter was last read; ok is false while it was read only once, and after
// it started again.
func (m *meter) rate(name string, v gosnmp.SnmpPDU, now time.Time) (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		m.last = map[string]counted{}
	}
	n := gosnmp.ToBigInt(v.Value).Uint64()
	had, seen := m.last[name]
	if seen && now.Sub(had.at) < atLeast {
		return had.rate, had.ok
	}
	next := counted{at: now, n: n}
	if seen && now.Sub(had.at) < 10*time.Minute {
		by, ok := n-had.n, n >= had.n
		// A 32-bit counter goes round; one that falls by more started again.
		if !ok && v.Type != gosnmp.Counter64 && had.n <= math.MaxUint32 {
			by = n + (math.MaxUint32 + 1 - had.n)
			ok = by < math.MaxUint32/2
		}
		if ok {
			next.rate, next.ok = float64(by)/now.Sub(had.at).Seconds(), true
		}
	}
	m.last[name] = next
	return next.rate, next.ok
}

// value is a port's point from the objects read for it.
func (p portPoint) value(got map[string]gosnmp.SnmpPDU, m *meter, v1 bool, now time.Time) (any, bool) {
	objects := p.objects(v1)
	switch p.what {
	case "up":
		v, ok := got[objects[0]]
		return whole(v) == 1, ok
	case "errors":
		in, a := got[objects[0]]
		out, b := got[objects[1]]
		if !a && !b {
			return nil, false
		}
		var n uint64
		for _, v := range []gosnmp.SnmpPDU{in, out} {
			if v.Value != nil {
				n += gosnmp.ToBigInt(v.Value).Uint64()
			}
		}
		return n, true
	}
	for _, o := range objects {
		if v, ok := got[o]; ok {
			r, known := m.rate(o, v, now)
			return math.Round(r * 8), known
		}
	}
	return nil, false
}

// ── read ──

// readPorts reads ports' points on the connection's client. A rate that nobody asked for before is read twice, a second
// apart.
func (c *conn) readPorts(ctx context.Context, items []*pb.Item) (map[uint32]*pb.Value, error) {
	v1 := c.g.Version == gosnmp.Version1
	out := map[uint32]*pb.Value{}
	todo := items
	for turn := 0; len(todo) > 0 && turn < 2; turn++ {
		if turn > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		var oids []string
		for _, it := range todo {
			p, _ := portAddress(it.GetAddress())
			for _, o := range p.objects(v1) {
				if !slices.Contains(oids, o) {
					oids = append(oids, o)
				}
			}
		}
		l := &line{g: c.g, cfg: c.cfg}
		got := map[string]gosnmp.SnmpPDU{}
		for some := range slices.Chunk(oids, perRequest) {
			unlock := c.lock(ctx)
			part, err := l.get(ctx, some...)
			unlock()
			if err != nil {
				return nil, err
			}
			maps.Copy(got, part)
		}
		now := time.Now()
		var again []*pb.Item
		for _, it := range todo {
			p, _ := portAddress(it.GetAddress())
			v, ok := p.value(got, &c.meter, v1, now)
			switch {
			case ok:
				out[it.GetItemId()] = drv.ToValue(it.GetItemId(), v, now.UnixMilli())
			default:
				out[it.GetItemId()] = drv.Bad(it.GetItemId(), drv.QualityBad, now.UnixMilli())
				if v != nil {
					again = append(again, it)
				}
			}
		}
		todo = again
	}
	return out, nil
}

// readTexts answers `cabling` and `traffic` once.
func (c *conn) readText(ctx context.Context, address string) (string, error) {
	l, err := c.cfg.open(ctx)
	if err != nil {
		return "", err
	}
	defer l.close()
	if address == pointCabling {
		s, err := look(ctx, l)
		if err != nil {
			return "", err
		}
		return asText(s), nil
	}
	m := &meter{}
	if _, err := traffic(ctx, l, m); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Second):
	}
	return traffic(ctx, l, m)
}

func asText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// traffic is every port's bits a second in and out and its errors; a port nothing is known of yet is left out.
func traffic(ctx context.Context, l *line, m *meter) (string, error) {
	t := &tables{ctx: ctx, a: l}
	columns := [][]string{{ifHCInOctets, ifInOctets}, {ifHCOutOctets, ifOutOctets}}
	got := map[string]gosnmp.SnmpPDU{}
	ports := map[int]bool{}
	take := func(column string) bool {
		rows := t.numbers(column)
		for n, v := range rows {
			got[column+"."+strconv.Itoa(n)] = v
			ports[n] = true
		}
		return len(rows) > 0
	}
	for _, of := range columns {
		if l.g.Version == gosnmp.Version1 || !take(of[0]) {
			take(of[1])
		}
	}
	take(ifInErrors)
	take(ifOutErrors)
	if t.err != nil {
		return "", t.err
	}
	now := time.Now()
	out := map[int][3]any{}
	for n := range ports {
		in, a := portPoint{n, "in"}.value(got, m, false, now)
		to, b := portPoint{n, "out"}.value(got, m, false, now)
		bad, _ := portPoint{n, "errors"}.value(got, m, false, now)
		if a && b {
			out[n] = [3]any{in, to, bad}
		}
	}
	return asText(out), nil
}

// ── followed ──

const (
	// The links are looked at this often, all of the cabling when one changed.
	linksEvery   = 30 * time.Second
	trafficEvery = 3 * time.Second
	// A look is given up after this long.
	lookMost = 2 * time.Minute
	// aliveEvery: with nothing else to read, an agent is asked this often whether it is there.
	aliveEvery = 5 * time.Second
)

// Neighbours name themselves every half a minute and addresses are heard as devices speak, so a change is looked at
// again a little later.
var lookAgain = []time.Duration{15 * time.Second, 45 * time.Second}

// every is how often all of the cabling is read while no link changes.
func (c Config) every() time.Duration {
	if c.CablingEveryMin <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(min(c.CablingEveryMin, 1440)) * time.Minute
}

// followText reports `cabling` or `traffic` whenever it changed, until ctx ends. An agent that does not answer is asked
// again: whether it is there at all is the connection's own to say.
func (c *conn) followText(ctx context.Context, it *pb.Item, report func([]*pb.Value)) {
	last := ""
	tell := func(s string) {
		if s != last {
			last = s
			report([]*pb.Value{drv.ToValue(it.GetItemId(), s, time.Now().UnixMilli())})
		}
	}
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}
	l, err := c.cfg.open(ctx)
	if err != nil {
		drv.Trace(c.id, "", nil, fmt.Sprintf("%s: %v", it.GetAddress(), err))
		return
	}
	defer l.close()
	if it.GetAddress() == pointTraffic {
		m := &meter{}
		for {
			if s, err := traffic(ctx, l, m); err == nil && s != "{}" {
				tell(s)
			}
			if !wait(trafficEvery) {
				return
			}
		}
	}

	var links string
	var due []time.Time
	for {
		now := time.Now()
		if s, err := linksOf(ctx, l); err == nil && s != links {
			if links != "" || len(due) == 0 {
				due = []time.Time{now}
				for _, d := range lookAgain {
					due = append(due, now.Add(d))
				}
			}
			links = s
		}
		if len(due) > 0 && !due[0].After(now) {
			lctx, cancel := context.WithTimeout(ctx, lookMost)
			s, err := look(lctx, l)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				drv.Trace(c.id, "", nil, "cabling: "+err.Error())
				due[0] = now.Add(linksEvery)
			} else {
				tell(asText(s))
				due = due[1:]
			}
			if len(due) == 0 {
				due = []time.Time{now.Add(c.cfg.every())}
			}
		}
		next := linksEvery
		if len(due) > 0 {
			next = max(time.Second, min(next, time.Until(due[0])))
		}
		if !wait(next) {
			return
		}
	}
}

// linksOf is what changes when a cable is moved: which ports have a link, and when the agent last heard of another
// neighbour.
func linksOf(ctx context.Context, a asker) (string, error) {
	at, err := a.get(ctx, lldpLastChange)
	if err != nil {
		return "", err
	}
	t := &tables{ctx: ctx, a: a}
	up := t.numbers(ifOperStatus)
	var b strings.Builder
	fmt.Fprintf(&b, "%d", whole(at[lldpLastChange]))
	for _, n := range slices.Sorted(maps.Keys(up)) {
		fmt.Fprintf(&b, " %d:%d", n, whole(up[n]))
	}
	return b.String(), t.err
}

// ── browsed ──

const branchPorts = "port"

// browsePorts lists the ports of a switch by their names, and the points of one.
func (c *conn) browsePorts(ctx context.Context, from string, limit int, send func(*pb.BrowseNode) error) error {
	l, err := c.cfg.open(ctx)
	if err != nil {
		return err
	}
	defer l.close()
	if from == branchPorts {
		t := &tables{ctx: ctx, a: l}
		types, names, descrs, aliases, up := t.numbers(ifType), t.numbers(ifName), t.numbers(ifDescr), t.numbers(ifAlias), t.numbers(ifOperStatus)
		if t.err != nil {
			return t.err
		}
		for _, n := range slices.Sorted(maps.Keys(types)) {
			if kind := whole(types[n]); !cabled[kind] && kind != bundled {
				continue
			}
			if limit--; limit < 0 {
				return nil
			}
			name := said(names[n])
			if name == "" {
				name = said(descrs[n])
			}
			if name == "" {
				name = strconv.Itoa(n)
			}
			if label := said(aliases[n]); label != "" && label != name {
				name += " " + label
			}
			node := &pb.BrowseNode{Address: fmt.Sprintf("%s/%d", branchPorts, n), Name: name, Parent: from, HasChildren: true}
			words := drv.Say("No link")
			if whole(up[n]) == 1 {
				words = drv.Say("Has a link")
			}
			if err := send(drv.Described(node, words)); err != nil {
				return err
			}
		}
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(from, branchPorts+"/"), 10, 32)
	if err != nil || n < 1 {
		return errors.New("a port is port/<ifIndex>")
	}
	for _, x := range []struct {
		what, name, unit string
		words            drv.Words
	}{
		{"up", "Link", "", drv.Say("Whether the port has a link: its cable is in, and the other end is on")},
		{"in", "Traffic in", "bit/s", drv.Say("What comes in on this port now")},
		{"out", "Traffic out", "bit/s", drv.Say("What goes out on this port now")},
		{"errors", "Errors", "", drv.Say("Packets this port could not take or send, since the switch was switched on: a number that grows points to a bad cable or plug")},
	} {
		p := portPoint{int(n), x.what}
		node := &pb.BrowseNode{Address: fmt.Sprintf("port/%d/%s", n, x.what), Name: x.name, Parent: from, Readable: true, WireType: p.wireType(), Unit: x.unit, Count: 1}
		if err := send(drv.Described(node, x.words)); err != nil {
			return err
		}
	}
	return nil
}
