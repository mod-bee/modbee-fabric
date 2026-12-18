// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// recovers is a natively subscribed connection that recovers on its own (Recoverer): the test says when it is lost
// and back; a read gives 9.
type recovers struct {
	pushing
	recov             chan error
	reads, subscribes atomic.Int32
	stopped, closed   atomic.Bool
}

func (r *recovers) Recovering() <-chan error { return r.recov }
func (r *recovers) Close() error             { r.closed.Store(true); return nil }
func (r *recovers) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	r.reads.Add(1)
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		out[i] = &pb.Value{ItemId: it.GetItemId(), V: &pb.Value_U{U: 9}, Quality: QualityGood}
	}
	return out, nil
}
func (r *recovers) Subscribe(ctx context.Context, items []*pb.Item, ms uint32, report func([]*pb.Value)) (func(), error) {
	r.subscribes.Add(1)
	if _, err := r.pushing.Subscribe(ctx, items, ms, report); err != nil {
		return nil, err
	}
	return func() { r.stopped.Store(true) }, nil
}

type recoversProto struct{ conn *recovers }

func (p *recoversProto) Info() *pb.ProtocolInfo                     { return &pb.ProtocolInfo{Type: "r"} }
func (p *recoversProto) Validate(*pb.Item) (string, error)          { return "", nil }
func (p *recoversProto) Dial(context.Context, string) (Conn, error) { return p.conn, nil }

// valuesOut is the core's end of the subscription stream: the values sent.
type valuesOut struct {
	ctx context.Context
	ch  chan *pb.Value
}

func (o *valuesOut) Send(b *pb.ValueBatch) error {
	for _, v := range b.GetValues() {
		o.ch <- v
	}
	return nil
}
func (o *valuesOut) Context() context.Context           { return o.ctx }
func (o *valuesOut) Recv() (*pb.SubscriptionCtl, error) { <-o.ctx.Done(); return nil, o.ctx.Err() }

// A connection that recovers on its own keeps its subscription while it is lost: the link is RECONNECTING, its items
// NOT_CONNECTED, nothing is read through it and it is not closed; once it is back the link is UP and the items are
// read once.
func TestARecoveringConnectionIsKept(t *testing.T) {
	conn := &recovers{pushing: pushing{watched: watched{failed: make(chan error, 1)}, report: make(chan func([]*pb.Value), 2)},
		recov: make(chan error, 1)}
	h := NewHost("t", "t")
	l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "r"}, &recoversProto{conn}, newDialGate(Reconnect{BackoffBase: 10 * time.Millisecond}))
	state := func(want pb.LinkState) {
		t.Helper()
		for deadline := time.After(5 * time.Second); ; {
			select {
			case ev := <-l.events:
				if ev.GetState() == want {
					return
				}
			case <-deadline:
				t.Fatalf("the link did not go %v", want)
			}
		}
	}
	go l.run()
	defer l.stop()
	state(pb.LinkState_UP)
	h.links["c"] = l
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &valuesOut{ctx: ctx, ch: make(chan *pb.Value, 16)}
	s := newSubscription(h, "c", &sender{stream: out})
	defer s.stopAll()
	s.apply(ctx, &pb.SubscriptionCtl{ScanClasses: []*pb.ScanClass{{Name: "1s", PeriodMs: 1000}},
		Add: []*pb.SubscriptionCtl_Assign{{Item: &pb.Item{ItemId: 1, Address: "x", BitIndex: -1}, ScanClass: "1s"}}})
	var report func([]*pb.Value)
	select {
	case report = <-conn.report:
	case <-time.After(5 * time.Second):
		t.Fatal("not subscribed")
	}
	next := func(what string) *pb.Value {
		t.Helper()
		select {
		case v := <-out.ch:
			return v
		case <-time.After(5 * time.Second):
			t.Fatalf("no value: %s", what)
		}
		return nil
	}
	report([]*pb.Value{{ItemId: 1, V: &pb.Value_U{U: 7}, Quality: QualityGood}})
	if v := next("the subscription's"); v.GetU() != 7 {
		t.Fatalf("reported %v", v)
	}

	conn.recov <- errors.New("the server's connection was lost")
	state(pb.LinkState_RECONNECTING)
	if v := next("not connected"); v.GetQuality() != QualityNotConnected {
		t.Fatalf("while lost: %v", v)
	}
	if got := l.read(ctx, []*pb.Item{{ItemId: 1, Address: "x", BitIndex: -1}}); got[0].GetQuality() != QualityNotConnected || conn.reads.Load() != 0 {
		t.Fatalf("a read while lost: %v, %d reads through the connection", got, conn.reads.Load())
	}
	if conn.closed.Load() || conn.stopped.Load() {
		t.Fatal("the connection or its subscription was closed while it recovered")
	}

	conn.recov <- nil
	state(pb.LinkState_UP)
	if v := next("read when back"); v.GetU() != 9 || v.GetQuality() != QualityGood {
		t.Fatalf("when back: %v", v)
	}
	if n, sub := conn.reads.Load(), conn.subscribes.Load(); n != 1 || sub != 1 || conn.stopped.Load() || conn.closed.Load() {
		t.Fatalf("when back: %d reads, %d subscribes, stopped %t, closed %t", n, sub, conn.stopped.Load(), conn.closed.Load())
	}
}
