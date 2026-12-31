// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/otfabric/go-s7comm/model"
	"github.com/otfabric/go-s7comm/wire"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestS7Addresses(t *testing.T) {
	for in, want := range map[string]string{
		"%DB1.DBW20": "%DB1.DBB20", "%DB1.DBX0.3": "%DB1.DBX0.3", "%db10.dbd4": "%DB10.DBB4", "%MW10": "%MB10",
		"%M0.1": "%M0.1", "%I0.0": "%I0.0", "%E1.2": "%I1.2", "%Q1.2": "%Q1.2", "%A0.0": "%Q0.0",
		"%PIW256": "%PIB256", "%PEB3": "%PIB3", "%PQD8": "%PQB8", "%PAW2": "%PQB2", "%T5": "%T5", "%C3": "%C3", "%Z7": "%C7",
		"%VW10": "%VB10", "%V10.3": "%V10.3", "%VX2.1": "%V2.1", "cpu:state": "CPU:STATE", "CPU:DIAGNOSTICS": "CPU:DIAGNOSTICS",
		"BLOCK:DB0010": "BLOCK:DB10", "block:ob1:body": "BLOCK:OB1:BODY", "BLOCK:SDB0": "BLOCK:SDB0",
	} {
		a, err := ParseAddress(in)
		if err != nil || a.String() != want {
			t.Errorf("%s → %s, %v; want %s", in, a, err, want)
		}
	}
	for _, bad := range []string{"%DB0.DBW0", "%DB1.DBX0", "%MW10.1", "DB1.DBW0", "%PIW0.1", "%T70000", "%VW1.2", "CPU:CLOCK", "BLOCK:DB0", "BLOCK:XX1"} {
		if _, err := ParseAddress(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
	a, _ := ParseAddress("%V10.3")
	if a.Area != "DB1" || !a.Logo {
		t.Errorf("a LOGO! VM address is data block 1: %+v", a)
	}
}

func it(id uint32, addr string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
}

func typed(id uint32, addr string, w pb.WireType, s7Type string, n uint32) *pb.Item {
	x := it(id, addr, w)
	x.OptionsJson = fmt.Sprintf(`{"s7Type":%q}`, s7Type)
	x.StringLength = n
	return x
}

func TestS7BlocksPerAreaWithinThePDU(t *testing.T) {
	items := []*pb.Item{
		it(1, "%DB1.DBW0", pb.WireType_INT16),
		it(2, "%DB1.DBD10", pb.WireType_FLOAT32), // gap 8 → merged
		it(3, "%DB1.DBW190", pb.WireType_INT16),  // past the gap → its own block
		it(4, "%DB2.DBX0.1", pb.WireType_BOOL),
		it(5, "%MW0", pb.WireType_UINT16),
		it(6, "%T2", pb.WireType_INT32),
		it(7, "%T4", pb.WireType_INT32), // two timers on: the same block, by element
		it(8, "%PIW256", pb.WireType_UINT16),
		it(9, "CPU:STATE", pb.WireType_STRING),
		it(10, "%DB3.DBB0", pb.WireType_UINT8),
	}
	items[9].Count = 600 // larger than a block: its own, read in pieces
	blocks, system, bad := plan(items, 222)
	if len(bad) != 0 || len(system) != 1 {
		t.Fatal(bad, system)
	}
	var tags []string
	for _, b := range blocks {
		a := area(b.area, b.first, b.n)
		tags = append(tags, fmt.Sprintf("%v/%d:%d+%d", a.Area, a.DBNumber, a.Start, a.Size))
	}
	db, m := model.AreaDB, model.AreaMerkers
	want := []string{fmt.Sprintf("%v/1:0+14", db), fmt.Sprintf("%v/1:190+2", db), fmt.Sprintf("%v/2:0+1", db), fmt.Sprintf("%v/3:0+600", db),
		fmt.Sprintf("%v/0:0+2", m), fmt.Sprintf("%v/0:256+2", model.Area(wire.AreaPeripheral)), fmt.Sprintf("%v/0:2+3", model.AreaTimer)}
	if fmt.Sprint(tags) != fmt.Sprint(want) {
		t.Fatalf("%v, want %v", tags, want)
	}
	if b := blocks[len(blocks)-1]; b.unit != 2 || b.items[1].offset != 2 {
		t.Errorf("timers: %+v", b)
	}
}

func TestS7Validation(t *testing.T) {
	for _, x := range []*pb.Item{
		it(1, "%DB1.DBB0", pb.WireType_STRING),               // no length
		it(2, "%DB1.DBW0", pb.WireType_BOOL),                 // no bit
		it(3, "%T1", pb.WireType_STRING),                     // a timer is a number
		it(4, "%C1", pb.WireType_DATETIME),                   // a counter is a number
		typed(5, "%DB1.DBB0", pb.WireType_INT16, "DTL", 0),   // a date reads as text
		typed(6, "%DB1.DBB0", pb.WireType_STRING, "TIME", 0), // a duration is a number
		typed(7, "%DB1.DBB0", pb.WireType_STRING, "ANY", 4),  // no such type
		it(8, "CPU:IDENTITY", pb.WireType_INT16),
		it(9, "BLOCK:DB1:BODY", pb.WireType_JSON),
		typed(10, "%DB1.DBB0", pb.WireType_STRING, "WSTRING", 0),
		it(11, "%DB1.DBB0", pb.WireType_JSON),
	} {
		if _, err := New().Validate(x); err == nil {
			t.Errorf("item %d (%s as %s) should be refused", x.ItemId, x.Address, x.WireType)
		}
	}
	for _, x := range []*pb.Item{
		typed(1, "%DB1.DBB0", pb.WireType_STRING, "WSTRING", 100), typed(2, "%DB1.DBB0", pb.WireType_DATETIME, "DTL", 0),
		typed(3, "%DB1.DBB0", pb.WireType_INT64, "LTIME", 0), it(4, "%T1", pb.WireType_UINT32), it(5, "CPU:STATE", pb.WireType_UINT8),
		it(6, "CPU:DIAGNOSTICS", pb.WireType_JSON), it(7, "BLOCK:OB1:BODY", pb.WireType_BYTES), typed(8, "%DB1.DBB0", pb.WireType_STRING, "auto", 10),
	} {
		if _, err := New().Validate(x); err != nil {
			t.Errorf("item %d: %v", x.ItemId, err)
		}
	}
}

// roundTrip encodes a value of a point and reads it back.
func roundTrip(t *testing.T, x *pb.Item, in, want any, wantBytes []byte) {
	t.Helper()
	a, f, err := validate(x)
	if err != nil {
		t.Fatalf("%s: %v", x.Address, err)
	}
	b, err := encodeElem(f, x, in)
	if err != nil {
		t.Fatalf("%s encode %v: %v", x.Address, in, err)
	}
	if wantBytes != nil && !bytes.Equal(b, wantBytes) {
		t.Errorf("%s: % X, want % X", x.Address, b, wantBytes)
	}
	got, err := decode(placed{item: x, addr: a, f: f}, b)
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: %v (%T), %v; want %v", x.Address, got, got, err, want)
	}
}

func TestS7Types(t *testing.T) {
	roundTrip(t, it(1, "%DB1.DBD0", pb.WireType_FLOAT32), 123.5, 123.5, []byte{0x42, 0xF7, 0, 0})
	roundTrip(t, it(2, "%DB1.DBD0", pb.WireType_FLOAT64), 1.25, 1.25, nil)
	roundTrip(t, it(3, "%DB1.DBD0", pb.WireType_INT64), int64(-5), -5, nil)
	roundTrip(t, typed(4, "%DB1.DBB0", pb.WireType_STRING, "", 6), "Pmp", "Pmp", []byte{6, 3, 'P', 'm', 'p', 0, 0, 0})
	roundTrip(t, typed(5, "%DB1.DBB0", pb.WireType_STRING, "WSTRING", 3), "Grü", "Grü", []byte{0, 3, 0, 3, 0, 'G', 0, 'r', 0, 0xFC})
	roundTrip(t, typed(6, "%DB1.DBB0", pb.WireType_STRING, "CHAR", 4), "ab", "ab", []byte{'a', 'b', 0, 0})
	roundTrip(t, typed(7, "%DB1.DBB0", pb.WireType_STRING, "WCHAR", 0), "é", "é", []byte{0, 0xE9})
	roundTrip(t, typed(8, "%DB1.DBW0", pb.WireType_INT32, "S5TIME", 0), int64(585000), 585000, []byte{0x25, 0x85})
	roundTrip(t, typed(9, "%DB1.DBW0", pb.WireType_INT32, "S5TIME", 0), int64(120), 120, []byte{0x00, 0x12})
	roundTrip(t, typed(10, "%DB1.DBD0", pb.WireType_INT32, "TIME", 0), int64(-1500), -1500, []byte{0xFF, 0xFF, 0xFA, 0x24})
	roundTrip(t, typed(11, "%DB1.DBD0", pb.WireType_INT64, "LTIME", 0), int64(3000000000), int64(3000000000), nil)
	roundTrip(t, typed(12, "%DB1.DBW0", pb.WireType_DATETIME, "DATE", 0), "2026-10-26", "2026-10-26", []byte{0x34, 0x87})
	roundTrip(t, typed(13, "%DB1.DBD0", pb.WireType_STRING, "TIME_OF_DAY", 0), "08:30:15.250", "08:30:15.250", nil)
	roundTrip(t, typed(14, "%DB1.DBD0", pb.WireType_UINT32, "TIME_OF_DAY", 0), int64(1000), 1000, []byte{0, 0, 0x03, 0xE8})
	roundTrip(t, typed(15, "%DB1.DBD0", pb.WireType_DATETIME, "LTIME_OF_DAY", 0), "23:59:59.000000001", "23:59:59.000000001", nil)
	roundTrip(t, it(16, "%DB1.DBB0", pb.WireType_DATETIME), "2026-10-26T08:30:15.123", "2026-10-26T08:30:15.123",
		[]byte{0x26, 0x10, 0x26, 0x08, 0x30, 0x15, 0x12, 0x32})
	roundTrip(t, typed(17, "%DB1.DBB0", pb.WireType_DATETIME, "DTL", 0), "2026-10-26T08:30:15.5", "2026-10-26T08:30:15.500000000",
		[]byte{0x07, 0xEA, 10, 26, 2, 8, 30, 15, 0x1D, 0xCD, 0x65, 0x00})
	roundTrip(t, typed(18, "%DB1.DBB0", pb.WireType_DATETIME, "LDT", 0), "2026-10-26T08:30:15", "2026-10-26T08:30:15.000000000", nil)
	roundTrip(t, it(19, "%T1", pb.WireType_UINT32), int64(9990000), 9990000, []byte{0x39, 0x99})
	roundTrip(t, it(20, "%C1", pb.WireType_INT16), int64(17), 17, []byte{0x00, 0x17})
}

func TestS7EncodeRefusals(t *testing.T) {
	for _, c := range []struct {
		x *pb.Item
		v any
	}{
		{typed(1, "%DB1.DBB0", pb.WireType_STRING, "", 3), "four"},
		{typed(2, "%DB1.DBB0", pb.WireType_STRING, "WSTRING", 1), "ab"},
		{typed(3, "%DB1.DBW0", pb.WireType_INT32, "S5TIME", 0), int64(10000000)},
		{it(4, "%C1", pb.WireType_INT16), int64(1000)},
		{typed(5, "%DB1.DBB0", pb.WireType_DATETIME, "DATE", 0), "1980-01-01"},
		{typed(6, "%DB1.DBB0", pb.WireType_DATETIME, "DTL", 0), "yesterday"},
		{typed(7, "%DB1.DBD0", pb.WireType_INT32, "TIME", 0), 1.5},
		{typed(8, "%DB1.DBD0", pb.WireType_UINT32, "TIME_OF_DAY", 0), int64(86400000)},
		{typed(9, "%DB1.DBB0", pb.WireType_STRING, "CHAR", 0), "ab"},
	} {
		_, f, err := validate(c.x)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := encodeElem(f, c.x, c.v); err == nil {
			t.Errorf("item %d: %v should be refused", c.x.ItemId, c.v)
		}
	}
}

func TestS7Options(t *testing.T) {
	one, two := 0, 2
	for _, c := range []Config{
		{Host: "plc", Rack: &one, Slot: &two},
		{Host: "plc", ConnectionType: "PG"},
		{Host: "plc", ConnectionType: "op", MaxPDU: 960, RequestGapMs: 5},
		{Host: "plc", LocalTSAP: "0100", RemoteTSAP: "03.02"},
		{Host: "plc", AutoRackSlot: true},
	} {
		if _, err := c.options(context.Background()); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for _, c := range []Config{{}, {Host: "plc", ConnectionType: "HMI"}, {Host: "plc", LocalTSAP: "zz", RemoteTSAP: "0200"}, {Host: "plc", LocalTSAP: "0100"}} {
		if _, err := c.options(context.Background()); err == nil {
			t.Errorf("%+v should be refused", c)
		}
	}
}

func TestS7PrepareWrite(t *testing.T) {
	w := func(x *pb.Item, v *pb.Value) *pb.WriteItem { return &pb.WriteItem{Item: x, Value: v} }
	arr := it(1, "%DB1.DBW4", pb.WireType_INT16)
	arr.Count = 3
	addr, data, bit, err := prepareWrite(w(arr, &pb.Value{V: &pb.Value_Json{Json: "[1,-2,3]"}}))
	if err != nil || bit != nil || addr.DBNumber != 1 || addr.Start != 4 || !bytes.Equal(data, []byte{0, 1, 0xFF, 0xFE, 0, 3}) {
		t.Fatalf("array: %+v % X %v %v", addr, data, bit, err)
	}
	_, _, bit, err = prepareWrite(w(it(2, "%V3.5", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: true}}))
	if err != nil || bit == nil || bit.n != 5 || !bit.on {
		t.Fatalf("LOGO! bit: %v %v", bit, err)
	}
	for _, x := range []*pb.WriteItem{
		w(it(3, "%IW0", pb.WireType_INT16), &pb.Value{V: &pb.Value_I{I: 1}}),
		w(it(4, "%PIW0", pb.WireType_INT16), &pb.Value{V: &pb.Value_I{I: 1}}),
		w(it(5, "CPU:STATE", pb.WireType_STRING), &pb.Value{V: &pb.Value_S{S: "STOP"}}),
		w(arr, &pb.Value{V: &pb.Value_Json{Json: "[1]"}}),
		w(it(6, "%MW0", pb.WireType_INT16), &pb.Value{}),
	} {
		if _, _, _, err := prepareWrite(x); err == nil {
			t.Errorf("%s should be refused", x.Item.Address)
		}
	}
}
