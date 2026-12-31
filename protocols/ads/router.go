// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// systemService is the AMS port of the controller itself.
const systemService = 10000

// routers are the lines open to controllers. An AMS router keeps one TCP connection for each address that connects to
// it and drops the one before, so the connections of this program to one controller (its two PLC runtimes, a test
// beside the running connection) share one.
type routers struct {
	mu  sync.Mutex
	all map[string]*router
}

// router is one controller's: its line while somebody uses it.
type router struct {
	turn chan struct{} // who dials
	line *line
	// single: the controller has no sum commands, so each variable is a request of its own.
	single bool
}

type line struct {
	cl    *client.Client
	tcp   drv.Dialer
	id    ams.NetID
	r     *router
	users int
}

func (rs *routers) of(t target) *router {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	key := strings.ToLower(t.where) + "|" + t.local.String() + "|" + t.remote.String()
	r := rs.all[key]
	if r == nil {
		r = &router{turn: make(chan struct{}, 1)}
		rs.all[key] = r
	}
	return r
}

// take gives the line to a controller, dialled when there is none that is up.
func (rs *routers) take(ctx context.Context, t target) (*line, error) {
	r := rs.of(t)
	select {
	case r.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.turn }()
	rs.mu.Lock()
	if l := r.line; l != nil && l.cl.Err() == nil {
		l.users++
		rs.mu.Unlock()
		l.tcp.Share(ctx)
		return l, nil
	}
	single := r.single
	rs.mu.Unlock()
	tcp := drv.LineDialer(ctx)
	c, err := dial(ctx, tcp, t, single)
	if err != nil {
		return nil, err
	}
	l := &line{cl: c.Client, tcp: tcp, id: c.NetID, r: r, users: 1}
	rs.mu.Lock()
	r.line = l
	rs.mu.Unlock()
	return l, nil
}

// give takes a user off a line; the last one closes it.
func (rs *routers) give(l *line) error {
	rs.mu.Lock()
	l.users--
	last := l.users == 0
	if last && l.r.line == l {
		l.r.line = nil
	}
	rs.mu.Unlock()
	if !last {
		return nil
	}
	return l.cl.Close()
}

// oneByOne remembers that a controller has no sum commands and ends its line: the next one does without them.
func (rs *routers) oneByOne(l *line) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	l.r.single = true
	if l.r.line == l {
		l.r.line = nil
	}
}

// silent ends a line on which not even the controller itself answers any more, so that everybody on it dials anew; a
// line whose controller answers stays: only the one PLC runtime is silent then.
func (rs *routers) silent(ctx context.Context, l *line) {
	_, err := l.cl.Device(ams.Addr{NetID: l.id, Port: systemService}).State(ctx)
	var code adscodec.ReturnCode
	if err != nil && !errors.As(err, &code) {
		_ = l.cl.Close()
	}
}
