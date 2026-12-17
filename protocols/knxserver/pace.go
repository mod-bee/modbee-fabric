// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

// The server's own group writes (a transmitting row's change, server.go), paced. go-knx's server queues what it sends
// for each tunnelling client and for routing (server.WithQueueSize, 128 telegrams each) and drops what a full queue
// cannot take; its routing sender goes at most server.DefaultRoutingRate (50) a second and pauses on another router's
// ROUTING_BUSY. Changes of many rows at once (a program's cold start, a map taken) would fill those queues and lose
// the newest values of some group addresses. The pacer hands the library at most `rate` telegrams a second, and keeps
// one telegram per group address waiting: a group address that changes again before its turn goes out once, with its
// newest value.

import (
	"context"
	"net"
	"sync"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/cemi"
)

// pacer sends the waiting telegrams in the order their group addresses first waited, at most one per gap.
type pacer struct {
	gap  time.Duration
	send func(*cemi.LData)

	mu      sync.Mutex
	pending map[knx.GroupAddress]*cemi.LData
	order   []knx.GroupAddress
	kick    chan struct{}
}

func newPacer(rate int, send func(*cemi.LData)) *pacer {
	p := &pacer{send: send, pending: map[knx.GroupAddress]*cemi.LData{}, kick: make(chan struct{}, 1)}
	if rate > 0 {
		p.gap = time.Second / time.Duration(rate)
	}
	return p
}

// put makes f the telegram waiting for its group address: in place of one already waiting (its turn kept), else last.
func (p *pacer) put(g knx.GroupAddress, f *cemi.LData) {
	p.mu.Lock()
	if _, waiting := p.pending[g]; !waiting {
		p.order = append(p.order, g)
	}
	p.pending[g] = f
	p.mu.Unlock()
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// waiting is how many group addresses wait.
func (p *pacer) waiting() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.order)
}

// next takes the first waiting telegram (nil: none).
func (p *pacer) next() *cemi.LData {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.order) == 0 {
		return nil
	}
	g := p.order[0]
	p.order = p.order[1:]
	f := p.pending[g]
	delete(p.pending, g)
	return f
}

// run sends until ctx ends.
func (p *pacer) run(ctx context.Context) {
	var last time.Time
	for {
		f := p.next()
		if f == nil {
			select {
			case <-ctx.Done():
				return
			case <-p.kick:
				continue
			}
		}
		if wait := time.Until(last.Add(p.gap)); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
		last = time.Now()
		p.send(f)
	}
}

// drops are the library's: what a full queue could not take (a client that does not keep up, or routing held by a
// ROUTING_BUSY longer than its queue lasts), kept in the status.
type drops struct {
	knx.NopMetrics
	s *Server
}

func (d drops) OnDropped(_ net.Addr, reason string) {
	switch reason {
	case "routing_rate":
		d.s.Fail("telegrams to the routing multicast group were dropped: another router asked for a pause (ROUTING_BUSY) longer than the queue lasts")
	case "queue_full":
		d.s.Fail("telegrams to a tunnelling client were dropped: it does not keep up")
	}
}
