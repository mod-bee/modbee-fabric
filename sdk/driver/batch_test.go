// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// silentConn sends a write and waits for its answer; called off, it says so in the item's status, as IEC 60870, DNP3,
// IEC 61850 and ADS do.
type silentConn struct {
	regConn
	sent int
}

func (c *silentConn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	c.sent++
	<-ctx.Done()
	return []*pb.WriteStatus{{ItemId: items[0].GetItem().GetItemId(), Error: "no answer"}}, nil
}

func (c *silentConn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.regConn.Read(ctx, items)
}

func bitsCalledOff(t *testing.T, n int) time.Duration {
	c := &silentConn{regConn: regConn{regs: map[string]int64{"R1": 0}}}
	l := &link{underWay: &underWay{}, spec: &pb.ConnectionSpec{ConnectionId: "c"}, conn: c}
	var items []*pb.WriteItem
	for i := 0; i < n; i++ {
		items = append(items, &pb.WriteItem{Item: &pb.Item{ItemId: uint32(i + 1), Address: "R1", WireType: pb.WireType_INT16, BitIndex: int32(i + 1)}, Value: &pb.Value{V: &pb.Value_B{B: true}}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	began := time.Now()
	_, err := l.write(ctx, items)
	<-l.underWay.ended()
	t.Logf("%d bits, %d sent, answered %v, settled after %s", n, c.sent, err, time.Since(began))
	return time.Since(began)
}

func TestOneBitCalledOffIsUnderWayUntilItsTimeIsUp(t *testing.T) {
	if took := bitsCalledOff(t, 1); took < 1500*time.Millisecond {
		t.Fatal("settled early")
	}
}

func TestASecondBitNeverSentDoesNotSayTheFirstWasNot(t *testing.T) {
	if took := bitsCalledOff(t, 2); took < 1500*time.Millisecond {
		t.Fatal("settled while the first bit's write may still act")
	}
}

// untold is a healthy line on a system that does not tell what its lines hold.
type untold struct{ taken chan struct{} }

func (u *untold) sent() uint64            { return 10 }
func (u *untold) arrived() (uint64, bool) { return 0, false }
func (u *untold) over() bool {
	select {
	case <-u.taken:
		return true
	default:
		return false
	}
}
func (u *untold) takeBack() { close(u.taken) }

func TestAnUnansweredWriteDoesNotEndAHealthyLineWhereTheSystemDoesNotTell(t *testing.T) {
	u := &underWay{}
	l := &untold{taken: make(chan struct{})}
	u.lines.add(l)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	leave := u.enter()
	<-ctx.Done() // a unit behind the same line that is switched off: the write is not answered
	u.end(ctx, silent, nil, leave)
	select {
	case <-l.taken:
		t.Fatal("the healthy line of every other unit was reset")
	case <-time.After(3 * time.Second):
	}
	ended := u.ended() // a hold waits for its end
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the line was not taken back for the hold")
	}
	if !l.over() {
		t.Fatal("ended with the write perhaps still in the line")
	}
}

// partConn answers the first items and says NeverSent of a request called off.
type partConn struct{ regConn }

func (c *partConn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	if items[0].GetItem().GetWireType() == pb.WireType_FLOAT32 {
		<-ctx.Done()
		return nil, NeverSent(ctx.Err())
	}
	return c.regConn.Write(ctx, items)
}

// A bit goes, then the plain items are called off before they left: the request may act all the same.
func TestPlainItemsNeverSentDoNotSpeakForTheBitBeforeThem(t *testing.T) {
	bit := &pb.WriteItem{Item: &pb.Item{ItemId: 1, Address: "R1", WireType: pb.WireType_INT16, BitIndex: 1}, Value: &pb.Value{V: &pb.Value_B{B: true}}}
	plain := &pb.WriteItem{Item: &pb.Item{ItemId: 2, Address: "R2", WireType: pb.WireType_FLOAT32, BitIndex: -1}, Value: &pb.Value{V: &pb.Value_D{D: 1}}}
	for _, c := range []struct {
		items []*pb.WriteItem
		now   bool
	}{{[]*pb.WriteItem{bit, plain}, false}, {[]*pb.WriteItem{plain}, true}} {
		l := &link{underWay: &underWay{}, spec: &pb.ConnectionSpec{ConnectionId: "c"}, conn: &partConn{regConn{regs: map[string]int64{"R1": 0}}}}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		time.AfterFunc(100*time.Millisecond, cancel)
		began := time.Now()
		_, _ = l.write(ctx, c.items)
		<-l.underWay.ended()
		if took := time.Since(began); (took < 500*time.Millisecond) != c.now {
			t.Errorf("%d items: settled after %s", len(c.items), took)
		}
		cancel()
	}
}

// The items a request did not come to say so.
func TestItemsNotReachedSayThatNothingWasSent(t *testing.T) {
	c := &silentConn{regConn: regConn{regs: map[string]int64{"R1": 0}}}
	l := &link{underWay: &underWay{}, spec: &pb.ConnectionSpec{ConnectionId: "c"}, conn: c}
	bit := func(id uint32) *pb.WriteItem {
		return &pb.WriteItem{Item: &pb.Item{ItemId: id, Address: "R1", WireType: pb.WireType_INT16, BitIndex: int32(id)}, Value: &pb.Value{V: &pb.Value_B{B: true}}}
	}
	plain := &pb.WriteItem{Item: &pb.Item{ItemId: 3, Address: "R1", WireType: pb.WireType_INT16, BitIndex: -1}, Value: &pb.Value{V: &pb.Value_I{I: 1}}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond) // out of time, not called off
	defer cancel()
	res, err := l.write(ctx, []*pb.WriteItem{bit(1), bit(2), plain})
	if err != nil || len(res) != 3 || c.sent != 1 {
		t.Fatalf("%v, %v, %d sent", res, err, c.sent)
	}
	for _, st := range res[1:] {
		if st.GetOk() || st.GetCause().GetCode() != CauseRefused || st.GetItemId() == 0 {
			t.Errorf("%v", st)
		}
	}
}
