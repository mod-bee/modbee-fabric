// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"testing"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A bit written alone goes with Read_Modify_Write_Tag; a controller without it is not written at all, and says why.
func TestABitWrittenAloneOrNotAtAll(t *testing.T) {
	tg := startTarget(t)
	c := tg.dial(t, nil)
	points := []struct {
		it   *pb.Item
		want string
	}{
		{item(2, "Flags.3", pb.WireType_BOOL, 1), "[264]"},
		{&pb.Item{ItemId: 3, Address: "Flags", WireType: pb.WireType_BOOL, BitIndex: 0, Count: 1}, "[265]"},
	}
	attr := &pb.Item{ItemId: 5, Address: "@4/150/3", WireType: pb.WireType_BOOL, BitIndex: 2, Count: 1}
	flags := item(1, "Flags", pb.WireType_INT32, 1)
	alone := func(it *pb.Item, v any) *pb.WriteStatus {
		t.Helper()
		res, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0), Alone: true}})
		must(t, err)
		return res[0]
	}
	if e := write(t, c, flags, int64(0x100)); e != "" {
		t.Fatal(e)
	}
	for _, p := range points {
		if st := alone(p.it, true); !st.GetOk() {
			t.Fatalf("%s: %s", p.it.GetAddress(), st.GetError())
		}
		if got := show(read(t, c, flags)); got != p.want {
			t.Fatalf("%s: Flags is %s, want %s", p.it.GetAddress(), got, p.want)
		}
	}
	// An integer point with a bit index, as the driver host asks for it.
	of := &pb.Item{ItemId: 4, Address: "Flags", WireType: pb.WireType_INT32, BitIndex: 31, Count: 1}
	st, done, err := c.(drv.BitWriter).WriteBit(context.Background(), of, true)
	if err != nil || !done || !st.GetOk() || show(read(t, c, flags)) != "[-2147483383]" {
		t.Fatalf("bit 31: %v %v %v, Flags %s", st, done, err, show(read(t, c, flags)))
	}

	// An attribute is written with all its octets.
	if st := alone(attr, true); st.GetOk() || st.GetCause().GetCode() != drv.CauseShared {
		t.Fatalf("a bit of an attribute: %v", st)
	}
	if e := write(t, c, attr, true); e != "" || show(read(t, c, attr)) != "[true]" {
		t.Fatalf("a bit of an attribute, written with the others: %q %s", e, show(read(t, c, attr)))
	}

	c.(*conn).noRMW = true
	for _, p := range points {
		if st := alone(p.it, false); st.GetOk() || st.GetCause().GetCode() != drv.CauseShared {
			t.Fatalf("%s: %v", p.it.GetAddress(), st)
		}
	}
	if _, done, err := c.(drv.BitWriter).WriteBit(context.Background(), of, false); done || err != nil {
		t.Fatalf("bit 31: %v %v", done, err)
	}
	if got := show(read(t, c, flags)); got != "[-2147483383]" {
		t.Fatalf("Flags is %s", got)
	}
	if e := write(t, c, points[0].it, false); e != "" || show(read(t, c, flags)) != "[-2147483391]" {
		t.Fatalf("written whole: %q, Flags %s", e, show(read(t, c, flags)))
	}
}
