// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type plannedConn struct{ plans, reads atomic.Int32 }

func (c *plannedConn) Identity(context.Context) (string, error) { return "", nil }
func (c *plannedConn) Read(context.Context, []*pb.Item) ([]*pb.Value, error) {
	panic("a Planner is read by its plan")
}
func (c *plannedConn) Write(context.Context, []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	return nil, nil
}
func (c *plannedConn) Close() error { return nil }
func (c *plannedConn) Plan(items []*pb.Item) ReadPlan {
	c.plans.Add(1)
	return plan{c, items}
}

type plan struct {
	c     *plannedConn
	items []*pb.Item
}

func (p plan) Read(context.Context) ([]*pb.Value, error) {
	p.c.reads.Add(1)
	out := make([]*pb.Value, len(p.items))
	for i, it := range p.items {
		out[i] = ToValue(it.GetItemId(), int64(i), 0)
	}
	return out, nil
}

type plannedProto struct{ c *plannedConn }

func (p *plannedProto) Info() *pb.ProtocolInfo                     { return &pb.ProtocolInfo{Type: "p"} }
func (p *plannedProto) Validate(*pb.Item) (string, error)          { return "", nil }
func (p *plannedProto) Dial(context.Context, string) (Conn, error) { return p.c, nil }

func TestAScanClassIsPlannedOnceAndReadByItsPlan(t *testing.T) {
	c := &plannedConn{}
	l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "p"}, &plannedProto{c}, newDialGate(Reconnect{}))
	go l.run()
	defer l.stop()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if conn, _ := l.current(); conn != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not dialled")
		}
	}
	rs := newReadSet([]*pb.Item{{ItemId: 1, BitIndex: -1}, {ItemId: 2, BitIndex: -1}})
	for range 10 {
		if v := l.readSet(context.Background(), rs, nil); len(v) != 2 || v[1].GetV().(*pb.Value_I).I != 1 {
			t.Fatalf("read %v", v)
		}
	}
	if c.plans.Load() != 1 || c.reads.Load() != 10 {
		t.Fatalf("%d plans for %d reads", c.plans.Load(), c.reads.Load())
	}
}
