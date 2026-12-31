// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A device of 16-bit registers that knows nothing of bits.
type regConn struct{ regs map[string]int64 }

func (c *regConn) Identity(context.Context) (string, error) { return "", nil }
func (c *regConn) Close() error                             { return nil }
func (c *regConn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		if it.GetBitIndex() >= 0 {
			panic("the driver was asked for a bit")
		}
		out[i] = ToValue(it.GetItemId(), c.regs[it.GetAddress()], 1)
	}
	return out, nil
}
func (c *regConn) Write(_ context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		v, _ := FromValue(w.GetValue())
		c.regs[w.GetItem().GetAddress()] = v.(int64)
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: true}
	}
	return out, nil
}

func TestTheHostReadsAndWritesABitOfAnIntegerForEveryDriver(t *testing.T) {
	c := &regConn{regs: map[string]int64{"R1": 0b1001}}
	l := &link{underWay: &underWay{}, spec: &pb.ConnectionSpec{ConnectionId: "c"}, conn: c}
	bit := func(id uint32, b int32) *pb.Item {
		return &pb.Item{ItemId: id, Address: "R1", WireType: pb.WireType_INT16, BitIndex: b}
	}
	got := l.read(context.Background(), []*pb.Item{bit(1, 3), bit(2, 1), {ItemId: 3, Address: "R1", WireType: pb.WireType_INT16, BitIndex: -1}})
	if got[0].GetB() != true || got[1].GetB() != false || got[2].GetI() != 9 {
		t.Fatalf("read %v", got)
	}
	res, err := l.write(context.Background(), []*pb.WriteItem{
		{Item: bit(4, 1), Value: &pb.Value{V: &pb.Value_B{B: true}}},
		{Item: bit(5, 3), Value: &pb.Value{V: &pb.Value_B{B: false}}},
	})
	if err != nil || !res[0].GetOk() || !res[1].GetOk() || res[0].GetItemId() != 4 {
		t.Fatalf("write %v %v", res, err)
	}
	if c.regs["R1"] != 0b0011 {
		t.Fatalf("register %b, want 11", c.regs["R1"])
	}
	if res, _ := l.write(context.Background(), []*pb.WriteItem{{Item: bit(6, 2), Value: &pb.Value{V: &pb.Value_S{S: "maybe"}}}}); res[0].GetOk() {
		t.Fatal("a bit took \"maybe\"")
	}
}

func TestABitIsWrittenAloneOrNotAtAll(t *testing.T) {
	c := &regConn{regs: map[string]int64{"R1": 0b1001}}
	l := &link{underWay: &underWay{}, spec: &pb.ConnectionSpec{ConnectionId: "c"}, conn: c}
	w := &pb.WriteItem{Item: &pb.Item{ItemId: 7, Address: "R1", WireType: pb.WireType_INT16, BitIndex: 1}, Value: &pb.Value{V: &pb.Value_B{B: true}}, Alone: true}
	res, err := l.write(context.Background(), []*pb.WriteItem{w})
	if err != nil || res[0].GetOk() || res[0].GetCause().GetCode() != CauseShared || c.regs["R1"] != 0b1001 {
		t.Fatalf("%v %v, register %b", res, err, c.regs["R1"])
	}
	// A bit the protocol addresses itself, on a driver that does not say that it writes one alone.
	w.Item.WireType = pb.WireType_BOOL
	if res, err = l.write(context.Background(), []*pb.WriteItem{w}); err != nil || res[0].GetCause().GetCode() != CauseShared || c.regs["R1"] != 0b1001 {
		t.Fatalf("%v %v, register %b", res, err, c.regs["R1"])
	}
}
