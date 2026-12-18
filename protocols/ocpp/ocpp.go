// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ocpp is the gateway as an OCPP central system (CSMS) for EV charging stations, on otfabric's go-ocpp: OCPP
// 1.6J, 2.0.1 and 2.1 over WebSocket, security profiles 0 to 3. Stations connect to the gateway, so a connection is
// the listening central system and each station that connects a folder of points under its identity (address.go):
// what it reports, and what the central system asks of it (any request of its version too, as call/<Action>), written
// through the gateway's one write path.
//
// The link is up once a connected station has sent a message, as a PubSub subscriber's is once publishers are heard,
// and while one stays connected; a station not connected reads as not connected (522), its connected point false.
package ocpp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Protocol is the OCPP central system connection type.
type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (*Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "ocpp", Label: "OCPP (central system)", Operations: []string{"read", "write", "subscribe", "browse", "test"}}
}

func (*Protocol) Validate(it *pb.Item) (string, error) {
	if _, err := parse(it.GetAddress()); err != nil {
		return "", err
	}
	if it.GetWireType() == pb.WireType_WIRE_UNSPECIFIED {
		return "", fmt.Errorf("%s: a point needs a wire type", it.GetAddress())
	}
	return strings.TrimSpace(it.GetAddress()), nil
}

// dialWait is how long a dial waits for a first station before it says none is connected.
const dialWait = 10 * time.Second

func (*Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	cfg, err := parseConfig(configJSON)
	if err != nil {
		return nil, err
	}
	ep, err := acquire(cfg)
	if err != nil {
		return nil, err
	}
	if err := ep.waitForStation(ctx, dialWait); err != nil {
		ep.release()
		return nil, err
	}
	c := &conn{ep: ep, failed: make(chan error, 1)}
	ep.mu.Lock()
	ep.conns[c] = true
	ep.mu.Unlock()
	return c, nil
}

// conn is one connection's hold on a central system.
type conn struct {
	ep       *endpoint
	failed   chan error
	failOnce sync.Once
	closed   sync.Once
}

func (c *conn) fail(err error) { c.failOnce.Do(func() { c.failed <- err }) }

func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) Close() error {
	c.closed.Do(func() {
		c.ep.mu.Lock()
		delete(c.ep.conns, c)
		c.ep.mu.Unlock()
		c.ep.release()
	})
	return nil
}

// Identity names the central system and the stations connected to it.
func (c *conn) Identity(ctx context.Context) (string, error) {
	var names []string
	for _, st := range c.ep.connectedStations() {
		n := st.id + " (OCPP " + st.versionText()
		if v, ok := st.get(ptBoot + "/vendor"); ok {
			n += ", " + fmt.Sprint(v.v)
			if m, ok := st.get(ptBoot + "/model"); ok {
				n += " " + fmt.Sprint(m.v)
			}
		}
		names = append(names, n+")")
	}
	if len(names) == 0 {
		return drv.Identified(ctx, drv.Say("OCPP central system on {address} ({scheme}, security profile {profile}): no charging station connected yet",
			"address", c.ep.addr, "scheme", c.ep.scheme(), "profile", c.ep.cfg.profile())), nil
	}
	return drv.Identified(ctx, drv.Say("OCPP central system on {address} ({scheme}, security profile {profile}): {stations}", "address", c.ep.addr,
		"scheme", c.ep.scheme(), "profile", c.ep.cfg.profile(), "stations", strings.Join(names, ", "))), nil
}

func (st *station) versionText() string {
	if s := st.peer(); s != nil {
		return s.Version().String()
	}
	return "-"
}

// Read reads each point: what its station last said, or for a configuration key or device model variable, the station
// asked now (each station once for all of its keys).
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	asks := map[*station][]int{}
	now := time.Now().UnixMilli()
	for i, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
			continue
		}
		if a.point == ptConnected && !a.scoped {
			st := c.ep.known(a.station)
			up := st != nil && st.peer() != nil
			out[i] = pbValue(it, value{v: up, at: time.Now()})
			continue
		}
		st := c.ep.known(a.station)
		if st == nil || st.peer() == nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityNotConnected, now)
			continue
		}
		if !a.scoped && (a.point == ptConfig || a.point == ptVariable) {
			asks[st] = append(asks[st], i)
			continue
		}
		if a.scoped && a.point == ptLimit {
			if _, known := st.get(cacheKey(a)); !known && st.askLimit(cacheKey(a)) {
				c.readLimit(ctx, st, a)
			}
		}
		out[i] = st.read(it, a)
	}
	for st, idx := range asks {
		st.readDevice(ctx, items, idx, out)
	}
	return out, nil
}

// limitRetry is how long a station that could not say a limit is left before it is asked again.
const limitRetry = 30 * time.Second

// askLimit says whether a charging limit not yet known is due to be asked of the station (once per limitRetry).
func (st *station) askLimit(key string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.limitAsked == nil {
		st.limitAsked = map[string]time.Time{}
	}
	if at, ok := st.limitAsked[key]; ok && time.Since(at) < limitRetry {
		return false
	}
	st.limitAsked[key] = time.Now()
	return true
}

// readLimit asks the station the limit a connector charges at now, so the point reads it before anyone writes one.
func (c *conn) readLimit(ctx context.Context, st *station, a addr) {
	p := st.peer()
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.ep.cfg.timeout())
	defer cancel()
	if v, ok := (&stationSession{st: st, p: p}).currentLimit(ctx, a.connector, a.arg); ok {
		st.set(cacheKey(a), v)
	}
}

// read is a point's value from what the station said.
func (st *station) read(it *pb.Item, a addr) *pb.Value {
	key := cacheKey(a)
	v, ok := st.get(key)
	if !ok {
		return drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
	}
	return pbValue(it, v)
}

// cacheKey is the key a point's value is kept under on its station.
func cacheKey(a addr) string {
	switch {
	case a.scoped:
		return a.where() + "/" + a.rest()
	case a.point == ptVariable:
		return ptVariable + "/" + a.variable.key()
	case a.point == ptDataTransfer:
		k := ptDataTransfer + "/" + a.arg
		if a.arg2 != "" {
			k += "/" + a.arg2
		}
		return k
	case a.arg != "":
		return a.point + "/" + a.arg
	}
	return a.point
}

// Subscribe reports each point as its station says it. A goroutine of each station's reads and reports its points, so
// the station's message is answered at once (the listener only wakes the goroutine), and a slow read, such as a limit
// asked of the station, holds up neither the answer nor another station. A configuration key or device model variable
// is asked of the station every period, and reported at once when the station says it itself (NotifyEvent,
// NotifyReport).
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	type watched struct {
		it     *pb.Item
		a      addr
		polled bool // a configuration key or variable: asked of the station every period
	}
	byStation := map[string][]watched{}
	for _, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil {
			continue
		}
		byStation[a.station] = append(byStation[a.station], watched{it: it, a: a, polled: !a.scoped && (a.point == ptConfig || a.point == ptVariable)})
	}
	life, cancel := context.WithCancel(context.Background()) // the subscription's own, until its stop
	var stops []func()
	for id, ws := range byStation {
		st := c.ep.station(id)
		wake := make(chan struct{}, 1)
		stops = append(stops, st.listen(func(string) {
			select {
			case wake <- struct{}{}:
			default:
			}
		}))
		var polled, said []*pb.Item
		for _, w := range ws {
			if w.polled {
				polled = append(polled, w.it)
			} else {
				said = append(said, w.it)
			}
		}
		go func() {
			last := map[uint32]*pb.Value{}
			send := func(vs []*pb.Value) {
				var changed []*pb.Value
				for _, v := range vs {
					if p := last[v.GetItemId()]; p == nil || !drv.SameValue(p, v) {
						last[v.GetItemId()] = v
						changed = append(changed, v)
					}
				}
				if len(changed) > 0 {
					report(changed)
				}
			}
			// cached reads what the station said: its own points, and the configuration keys and variables it said
			// since they were asked (one it has not said is left to the poll, which tells why).
			cached := func() {
				vs, _ := c.Read(life, said)
				up := st.peer() != nil
				for _, w := range ws {
					if !w.polled {
						continue
					}
					if !up {
						vs = append(vs, drv.Bad(w.it.GetItemId(), drv.QualityNotConnected, time.Now().UnixMilli()))
					} else if v, ok := st.get(cacheKey(w.a)); ok {
						vs = append(vs, pbValue(w.it, v))
					}
				}
				send(vs)
			}
			poll := func() {
				if len(polled) > 0 {
					vs, _ := c.Read(life, polled)
					send(vs)
				}
			}
			var tick <-chan time.Time
			if len(polled) > 0 {
				t := time.NewTicker(time.Duration(max(periodMs, 1000)) * time.Millisecond)
				defer t.Stop()
				tick = t.C
			}
			poll()
			cached()
			for {
				select {
				case <-life.Done():
					return
				case <-wake:
					cached()
				case <-tick:
					poll()
				}
			}
		}()
	}
	return func() {
		cancel()
		for _, s := range stops {
			s()
		}
	}, nil
}
