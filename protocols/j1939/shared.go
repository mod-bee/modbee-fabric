// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	canbus "github.com/otfabric/go-canbus"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

// place is the gateway's place on a network. A network takes one device of each name and address, so a connection, and a
// browse or a test beside it, are on it as the same one.
type place struct {
	key    string
	opened chan struct{} // closed when it is, or could not be
	bus    *canbus.Bus
	node   *j1939bus.Node
	err    error

	mu    sync.Mutex
	conns []*conn // who gets its messages; replaced, never changed
	users int     // guarded by places
}

// places are the program's, by the bus and the station.
var places = struct {
	sync.Mutex
	of map[string]*place
}{of: map[string]*place{}}

// over says whether nobody can use the place any more.
func (p *place) over() bool {
	select {
	case <-p.opened:
	default:
		return false
	}
	if p.err != nil {
		return true
	}
	select {
	case <-p.bus.Done():
		return true
	default:
		return p.bus.State() == canbus.StateDown // an adapter that is gone ends nothing by itself
	}
}

// join has the connection take its place on the network.
func (c *conn) join(ctx context.Context) error {
	key := fmt.Sprintf("%+v %+v %+v", c.cfg.Link, c.cfg.Managed, c.cfg.Station)
	places.Lock()
	p := places.of[key]
	first := p == nil || p.over()
	if first {
		p = &place{key: key, opened: make(chan struct{})}
		places.of[key] = p
	}
	p.users++
	places.Unlock()
	if first {
		p.err = p.open(ctx, &c.cfg)
		close(p.opened)
	}
	select {
	case <-p.opened:
	case <-ctx.Done():
		p.leave(c)
		return ctx.Err()
	}
	if p.err != nil {
		p.leave(c)
		if !first && ctx.Err() == nil && (errors.Is(p.err, context.Canceled) || errors.Is(p.err, context.DeadlineExceeded)) {
			return c.join(ctx) // who opened it gave up, not this one
		}
		return p.err
	}
	p.mu.Lock()
	p.conns = append(slices.Clone(p.conns), c)
	p.mu.Unlock()
	c.place, c.bus, c.node = p, p.bus, p.node
	return nil
}

func (p *place) open(ctx context.Context, cfg *Config) error {
	if err := can.ManageInterface(cfg.Link, "classic", cfg.Managed); err != nil {
		return err
	}
	t, err := canlink.Open(ctx, cfg.Link, "classic", cfg.ListenOnly)
	if err != nil {
		return err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(cfg.Where()))
	if err != nil {
		_ = t.Close()
		return err
	}
	name, err := cfg.Name(AsReader)
	if err == nil {
		p.node, err = j1939bus.Start(ctx, b, j1939bus.Config{Listen: cfg.ListenOnly, Name: name, Address: cfg.Station.Address, OnMessage: p.take})
	}
	if err != nil {
		_ = b.Close()
		return err
	}
	p.bus = b
	return nil
}

func (p *place) take(m j1939bus.Message) {
	p.mu.Lock()
	conns := p.conns
	p.mu.Unlock()
	for _, c := range conns {
		c.take(m)
	}
}

// leave gives the place up for a connection; the last one takes the gateway off the network.
func (p *place) leave(c *conn) {
	p.mu.Lock()
	p.conns = slices.DeleteFunc(slices.Clone(p.conns), func(o *conn) bool { return o == c })
	p.mu.Unlock()
	places.Lock()
	defer places.Unlock()
	p.users--
	if p.users > 0 {
		return
	}
	if places.of[p.key] == p {
		delete(places.of, p.key)
	}
	// It is off before another may come: the bus takes one at a time when it is a serial line.
	select {
	case <-p.opened:
		if p.err == nil {
			p.node.Close()
			_ = p.bus.Close()
		}
	default:
	}
}
