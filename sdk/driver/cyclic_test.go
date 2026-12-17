// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// pushing is a connection with a native subscription whose reports the test makes; cyclic says whether it is Cyclic.
type pushing struct {
	watched
	cyclic bool
	report chan func([]*pb.Value)
}

func (p *pushing) Subscribe(_ context.Context, _ []*pb.Item, _ uint32, report func([]*pb.Value)) (func(), error) {
	p.report <- report
	return func() {}, nil
}

func (p *pushing) Cyclic() bool { return p.cyclic }

type pushingProto struct{ conn *pushing }

func (p *pushingProto) Info() *pb.ProtocolInfo                     { return &pb.ProtocolInfo{Type: "p"} }
func (p *pushingProto) Validate(*pb.Item) (string, error)          { return "", nil }
func (p *pushingProto) Dial(context.Context, string) (Conn, error) { return p.conn, nil }

// batches is the core's end of the subscription stream: when each batch came.
type batches struct {
	ctx context.Context
	at  chan time.Time
}

func (b *batches) Send(*pb.ValueBatch) error          { b.at <- time.Now(); return nil }
func (b *batches) Context() context.Context           { return b.ctx }
func (b *batches) Recv() (*pb.SubscriptionCtl, error) { <-b.ctx.Done(); return nil, b.ctx.Err() }

// A Cyclic connection's report (a cycle of I/O data) goes to the core at once, whatever the class's period; another
// native subscription's reports are gathered for gatherWindow.
func TestACyclicConnectionsReportGoesAtOnce(t *testing.T) {
	for _, cyclic := range []bool{true, false} {
		conn := &pushing{watched: watched{failed: make(chan error, 1)}, cyclic: cyclic, report: make(chan func([]*pb.Value), 1)}
		h := NewHost("t", "t")
		l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "p"}, &pushingProto{conn}, newDialGate(Reconnect{BackoffBase: 10 * time.Millisecond}))
		go l.run()
		for deadline := time.After(5 * time.Second); ; {
			select {
			case ev := <-l.events:
				if ev.GetState() != pb.LinkState_UP {
					continue
				}
			case <-deadline:
				t.Fatal("not up")
			}
			break
		}
		h.links["c"] = l
		ctx, cancel := context.WithCancel(context.Background())
		out := &batches{ctx: ctx, at: make(chan time.Time, 4)}
		s := newSubscription(h, "c", &sender{stream: out})
		s.apply(ctx, &pb.SubscriptionCtl{ScanClasses: []*pb.ScanClass{{Name: "1000ms", PeriodMs: 1000}},
			Add: []*pb.SubscriptionCtl_Assign{{Item: &pb.Item{ItemId: 1, Address: "x", BitIndex: -1}, ScanClass: "1000ms"}}})
		var report func([]*pb.Value)
		select {
		case report = <-conn.report:
		case <-time.After(5 * time.Second):
			t.Fatal("not subscribed")
		}
		began := time.Now()
		report([]*pb.Value{{ItemId: 1, V: &pb.Value_U{U: 7}, Quality: QualityGood}})
		var took time.Duration
		select {
		case at := <-out.at:
			took = at.Sub(began)
		case <-time.After(5 * time.Second):
			t.Fatal("no batch")
		}
		if cyclic && took >= gatherWindow/2 {
			t.Fatalf("a cyclic report took %v to the core (gathered?)", took)
		}
		if !cyclic && took < gatherWindow/2 {
			t.Fatalf("a native report took %v: not gathered for %v", took, gatherWindow)
		}
		s.stopAll()
		cancel()
		l.stop()
	}
}
