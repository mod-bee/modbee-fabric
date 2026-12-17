// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"math"
	"reflect"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func item(id uint32, addr string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
}

func TestAddressesAsPeopleWriteThem(t *testing.T) {
	for in, want := range map[string]string{
		"holding-register:1": "holding-register:1", "40001": "holding-register:1", "400001": "holding-register:1",
		"30010": "input-register:10", "00005": "coil:5", "10003": "discrete-input:3", "coil:2000": "coil:2000",
		"server-id": "server-id", "2.server-id:18": "2.server-id:18", "server-id:0": "server-id:0",
	} {
		a, err := ParseAddress(in)
		if err != nil || a.String() != want {
			t.Errorf("%s → %v, %v; want %s", in, a, err, want)
		}
	}
	for _, bad := range []string{"", "holding-register:0", "50001", "40000", "hr:1", "4", "server-id:251", "server-id:01"} {
		if _, err := ParseAddress(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestAPointMustFitItsTable(t *testing.T) {
	if _, _, err := validate(item(1, "server-id", pb.WireType_BOOL)); err == nil {
		t.Error("a run indicator with no server id length")
	}
	if _, _, err := validate(item(1, "coil:1", pb.WireType_FLOAT32)); err == nil {
		t.Error("a coil read as a float")
	}
	if _, _, err := validate(item(1, "holding-register:1", pb.WireType_STRING)); err == nil {
		t.Error("a string with no length")
	}
	big := item(1, "holding-register:1", pb.WireType_FLOAT32)
	big.Count = 63 // 126 registers
	if _, _, err := validate(big); err == nil {
		t.Error("a point past one request's 125 registers")
	}
	if _, n, err := validate(item(1, "holding-register:1", pb.WireType_FLOAT64)); err != nil || n != 4 {
		t.Errorf("float64 = %d registers, %v", n, err)
	}
}

func TestByteAndWordOrder(t *testing.T) {
	f := item(1, "holding-register:1", pb.WireType_FLOAT32)
	bits := math.Float32bits(123.5) // 0x42F70000
	hi, lo := uint16(bits>>16), uint16(bits)
	cases := []struct {
		o    order
		regs []uint16
	}{
		{order{}, []uint16{hi, lo}},                             // ABCD
		{order{wordLittle: true}, []uint16{lo, hi}},             // CDAB
		{order{byteLittle: true}, []uint16{swap(hi), swap(lo)}}, // BADC
		{order{true, true}, []uint16{swap(lo), swap(hi)}},       // DCBA
	}
	for _, c := range cases {
		v, err := decodeRegs(f, c.regs, c.o)
		if err != nil || v.(float64) != 123.5 {
			t.Errorf("%+v: %v %v", c.o, v, err)
		}
		back, err := encodeRegs(f, 123.5, c.o)
		if err != nil || !reflect.DeepEqual(back, c.regs) {
			t.Errorf("%+v: encoded %v, want %v", c.o, back, c.regs)
		}
	}
}

func swap(r uint16) uint16 { return r<<8 | r>>8 }

func TestBitsStringsAndArrays(t *testing.T) {
	b := item(1, "holding-register:1", pb.WireType_BOOL)
	b.BitIndex = 3
	if v, _ := decodeRegs(b, []uint16{0b1000}, order{}); v != true {
		t.Error("bit 3")
	}
	s := item(2, "holding-register:1", pb.WireType_STRING)
	s.StringLength = 5
	if v, _ := decodeRegs(s, []uint16{0x4142, 0x4300, 0}, order{}); v != "ABC" {
		t.Errorf("string %q", v)
	}
	a := item(3, "holding-register:1", pb.WireType_INT16)
	a.Count = 3
	if v, _ := decodeRegs(a, []uint16{1, 0xFFFF, 3}, order{}); !reflect.DeepEqual(v, []any{int64(1), int64(-1), int64(3)}) {
		t.Errorf("array %v", v)
	}
	if _, err := encodeRegs(item(4, "holding-register:1", pb.WireType_INT16), float64(40000), order{}); err == nil {
		t.Error("40000 written into an int16")
	}
}

func TestBytesAreWrittenAsTheyAreRead(t *testing.T) {
	it := &pb.Item{Address: "holding-register:1", WireType: pb.WireType_BYTES, StringLength: 3, BitIndex: -1}
	regs, err := encodeRegs(it, []byte{0x01, 0x02, 0x03}, order{})
	if err != nil || len(regs) != 2 || regs[0] != 0x0102 || regs[1] != 0x0300 {
		t.Fatalf("got %04x, %v", regs, err)
	}
	if _, err := encodeRegs(it, []byte{1, 2, 3, 4}, order{}); err == nil {
		t.Fatal("4 bytes into a 3-byte point")
	}
}
