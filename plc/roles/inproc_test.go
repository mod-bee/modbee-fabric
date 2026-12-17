// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// plainProto dials a connection that reads 42 and browses nothing.
type plainProto struct{}

func (plainProto) Info() *pb.ProtocolInfo                            { return &pb.ProtocolInfo{Type: "plain"} }
func (plainProto) Validate(*pb.Item) (string, error)                 { return "", nil }
func (plainProto) Dial(context.Context, string) (driver.Conn, error) { return plainConn{}, nil }

type plainConn struct{}

func (plainConn) Identity(context.Context) (string, error) { return "plain", nil }
func (plainConn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		out[i] = driver.ToValue(it.GetItemId(), int64(42), time.Now().UnixMilli())
	}
	return out, nil
}
func (plainConn) Write(_ context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: true}
	}
	return out, nil
}
func (plainConn) Close() error { return nil }

// The roles' calls of the in-process host: a refusal keeps its kind and words, an open connection's state and a
// subscription's values come back, and the connection's stream ends when it is closed.
func TestTheLocalHost(t *testing.T) {
	l := &localHost{h: driver.NewHost("plc", "test", plainProto{})}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := l.Write(ctx, &pb.WriteBatch{ConnectionId: "gone"})
	if driver.KindOf(err) != driver.FailedPrecondition || err.Error() != "connection gone is not open on this host" {
		t.Fatalf("write to a closed connection: %v", err)
	}
	open, err := l.Open(ctx, &pb.ConnectionSpec{ConnectionId: "c1", Type: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		ev, err := open.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if ev.GetState() == pb.LinkState_UP {
			break
		}
	}
	item := &pb.Item{ItemId: 7, Address: "x", WireType: pb.WireType_INT32, Count: 1}
	res, err := l.Write(ctx, &pb.WriteBatch{ConnectionId: "c1", Items: []*pb.WriteItem{{Item: item, Value: driver.ToValue(7, int64(1), 0)}}})
	if err != nil || len(res.GetItems()) != 1 || !res.GetItems()[0].GetOk() {
		t.Fatalf("write: %v %v", res, err)
	}
	sub, err := l.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctl := &pb.SubscriptionCtl{ConnectionId: "c1", ScanClasses: []*pb.ScanClass{{Name: "fast", PeriodMs: 50}},
		Add: []*pb.SubscriptionCtl_Assign{{Item: item, ScanClass: "fast"}}}
	if err := sub.Send(ctl); err != nil {
		t.Fatal(err)
	}
	item.ItemId = 99 // the host has its own copy
	b, err := sub.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if b.GetConnectionId() != "c1" || len(b.GetValues()) != 1 || b.GetValues()[0].GetItemId() != 7 || b.GetValues()[0].GetQuality() != driver.QualityGood {
		t.Fatalf("values: %v", b)
	}
	if _, err := l.Close(ctx, &pb.ConnectionRef{ConnectionId: "c1"}); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := open.Recv(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("the closed connection's stream ended with %v", err)
			}
			break
		}
	}
}

// A call whose context ends returns at once with the context's error, and the host's method sees its context end.
func TestACallGivenUpReturnsAtOnce(t *testing.T) {
	ended := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, err := call(ctx, &pb.Empty{}, func(c context.Context, _ *pb.Empty) (*pb.Empty, error) {
		<-c.Done()
		time.Sleep(time.Second) // the host still closing
		close(ended)
		return &pb.Empty{}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("got %v after %v", err, time.Since(t0))
	}
	<-ended
}

// A stream's sender waits once pipeDepth messages wait to be received; a caller that stops ends the host's side.
func TestAStreamHoldsPipeDepthThenWaitsAndEndsWithItsCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan int, 2*pipeDepth)
	hostErr := make(chan error, 1)
	s, err := start(ctx, func(h hostSide[pb.SubscriptionCtl, pb.ValueBatch]) error {
		for i := 0; ; i++ {
			if err := h.Send(&pb.ValueBatch{ConnectionId: "c"}); err != nil {
				hostErr <- err
				return nil
			}
			sent <- i
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(sent); n != pipeDepth {
		t.Fatalf("%d sent before the caller received any, want %d", n, pipeDepth)
	}
	if _, err := s.Recv(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(sent); n != pipeDepth+1 {
		t.Fatalf("%d sent after one received, want %d", n, pipeDepth+1)
	}
	cancel()
	select {
	case err := <-hostErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the host's send: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the host's side did not end with its caller")
	}
	if _, err := s.Recv(); !errors.Is(err, context.Canceled) {
		t.Fatalf("recv after the caller stopped: %v", err)
	}
	<-s.done
	if err := s.Send(&pb.SubscriptionCtl{}); !errors.Is(err, io.EOF) {
		t.Fatalf("send after the call ended: %v", err)
	}
}
