// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A plan read in parts: the first part's values are handed on while the second part is still being read.
type partsConn struct {
	plannedConn
	first chan struct{}
	gate  chan struct{}
}

func (c *partsConn) Plan(items []*pb.Item) ReadPlan { return partsPlan{c, items} }

type partsProto struct {
	plannedProto
	conn *partsConn
}

func (p *partsProto) Dial(context.Context, string) (Conn, error) { return p.conn, nil }

type partsPlan struct {
	c     *partsConn
	items []*pb.Item
}

func (p partsPlan) Read(ctx context.Context) ([]*pb.Value, error) { return p.ReadParts(ctx, nil) }

func (p partsPlan) ReadParts(ctx context.Context, part func([]*pb.Value)) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(p.items))
	for i, it := range p.items {
		out[i] = ToValue(it.GetItemId(), int64(i+1), 0)
		if part != nil {
			part([]*pb.Value{out[i]})
		}
		if i == 0 {
			close(p.c.first)
			<-p.c.gate // the second request answers only once the test has seen the first part
		}
	}
	return out, nil
}

func TestAPlanReadInPartsHandsEachPartOnAsItsRequestAnswers(t *testing.T) {
	c := &partsConn{first: make(chan struct{}), gate: make(chan struct{})}
	l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "p"}, &partsProto{conn: c}, newDialGate(Reconnect{}))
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
	got := make(chan []*pb.Value, 4)
	done := make(chan []*pb.Value, 1)
	rs := newReadSet([]*pb.Item{{ItemId: 1, BitIndex: -1}, {ItemId: 2, BitIndex: -1}})
	go func() { done <- l.readSet(context.Background(), rs, func(v []*pb.Value) { got <- v }) }()
	<-c.first
	select {
	case v := <-got:
		if len(v) != 1 || v[0].GetItemId() != 1 {
			t.Fatalf("first part %v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first part waited for the whole read")
	}
	close(c.gate)
	if all := <-done; len(all) != 2 {
		t.Fatalf("read %v", all)
	}
}

func TestAClassSaysOnceWhenItsScanOutrunsItsPeriodAndWhenItKeepsItAgain(t *testing.T) {
	s := &subscription{conn: "c"}
	slow := s.sayPace("1s", time.Second, 3*time.Second, false)
	if !slow || s.sayPace("1s", time.Second, 3*time.Second, slow) != true {
		t.Fatal("a slow scan is slow")
	}
	if s.sayPace("1s", time.Second, 200*time.Millisecond, true) {
		t.Fatal("a scan within its period is not slow")
	}
}
