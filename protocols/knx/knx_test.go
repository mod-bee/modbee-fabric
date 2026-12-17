// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"strings"
	"testing"

	"github.com/otfabric/go-knx/dpt"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func item(address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: 1, Address: address, WireType: w, BitIndex: -1}
}

func TestPointOfTakesTheDatapointTypesValue(t *testing.T) {
	for _, c := range []struct {
		address string
		w       pb.WireType
		kind    kind
		id      string
	}{
		{"1/2/3:DPT_Switch", pb.WireType_BOOL, kindBool, "1.001"},
		{"1/2/3:DPT_Value_Temp", pb.WireType_FLOAT32, kindFloat, "9.001"},
		{"1/2/3:DPT_Value_Temp", pb.WireType_INT32, kindFloat, "9.001"},
		{"1/2/3:DPT_Value_2_Count", pb.WireType_INT16, kindInt, "8.001"},
		{"1/2/3:DPT_Value_4_Ucount", pb.WireType_UINT32, kindUint, "12.001"},
		{"1/2/3:DPT_ActiveEnergy_V64", pb.WireType_INT64, kindInt, "29.010"},
		{"1/515:DPT_String_8859_1", pb.WireType_STRING, kindString, "16.001"},
		{"1/2/3:DPT_HVACMode", pb.WireType_UINT8, kindEnum, "20.102"},
		{"1/2/3:DPT_HVACMode", pb.WireType_STRING, kindEnum, "20.102"},
		{"1/2/3:DPT_StatusGen", pb.WireType_UINT8, kindBits, "21.001"},
		{"1/2/3:DPT_ForceSign", pb.WireType_JSON, kindBits, "21.100"},
		{"1/2/3:DPT_SceneNumber", pb.WireType_UINT8, kindUint, "17.001"},
		// The other spellings in use, for the names go-knx writes otherwise.
		{"1/2/3:DPT_FlowRate_m3h", pb.WireType_FLOAT32, kindFloat, "13.002"},
		{"1/2/3:DPT_TempRoomSetpSetF16_3", pb.WireType_JSON, kindStruct, "222.100"},
		{"1/2/3:DPT_ApparentEnergy_kVAh", pb.WireType_INT32, kindInt, "13.014"},
		{"1/2/3:DPT_ApparantEnergy_kVAh", pb.WireType_INT32, kindInt, "13.014"},
	} {
		p, err := pointOf(item(c.address, c.w))
		if err != nil {
			t.Fatalf("%s: %v", c.address, err)
		}
		if p.kind != c.kind || p.t.ID.String() != c.id || p.tag != c.address {
			t.Fatalf("%s: kind %d, %s", c.address, p.kind, p.t)
		}
	}
	// One group address, written with two or three levels.
	a, _ := pointOf(item("1/515:DPT_Switch", pb.WireType_BOOL))
	b, _ := pointOf(item("1/2/3:DPT_Switch", pb.WireType_BOOL))
	if a.ga != b.ga {
		t.Fatalf("1/515 is %s, 1/2/3 is %s", a.ga, b.ga)
	}
}

// Every datapoint type go-knx knows is carried and can be addressed: none is left without a kind, and each one's
// name (or another spelling of it, for a name an address cannot hold) makes an address.
func TestEveryDatapointTypeIsCarried(t *testing.T) {
	addressable := map[*dpt.Type]bool{}
	for name, d := range byName {
		if addressForm.MatchString("1/2/3:" + name) {
			addressable[d] = true
		}
	}
	for _, d := range dpt.All() {
		if _, ok := kindOf(d); !ok {
			t.Fatalf("%s (%s, kind %s) is not carried", d.Name, d.ID, d.Kind)
		}
		if !addressable[d] {
			t.Fatalf("%s (%s) has no name an address takes", d.Name, d.ID)
		}
	}
}

func TestPointOfRefusesWhatTheTypeDoesNotCarry(t *testing.T) {
	for _, c := range []struct {
		address string
		w       pb.WireType
		says    string
	}{
		{"1/2/3:DPT_Switch", pb.WireType_FLOAT32, "not read as float32"},
		{"1/2/3:DPT_Value_Temp", pb.WireType_STRING, "not read as string"},
		{"1/2/3:DPT_String_8859_1", pb.WireType_INT32, "not read as int32"},
		{"1/2/3:DPT_No_Such", pb.WireType_BOOL, "not a KNX datapoint type"},
		{"1/2/3", pb.WireType_BOOL, "not a KNX group address"},
	} {
		_, err := pointOf(item(c.address, c.w))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Fatalf("%s as %s: %v, want %q", c.address, c.w, err, c.says)
		}
	}
	it := item("1/2/3:DPT_Value_2_Count", pb.WireType_INT16)
	it.Count = 4
	if _, err := pointOf(it); err == nil {
		t.Fatal("a count was taken")
	}
}

func TestEncodeIsTheDatapointTypesBytes(t *testing.T) {
	p := func(a string) point {
		pt, err := pointOf(item(a, pb.WireType_FLOAT64))
		if err != nil {
			t.Fatal(err)
		}
		return pt
	}
	for _, c := range []struct {
		p    point
		in   any
		want []byte
	}{
		{p("1/2/3:DPT_Value_2_Count"), int64(-300), []byte{0xFE, 0xD4}},
		{p("1/2/3:DPT_Value_1_Ucount"), float64(200), []byte{200}},
		{p("1/2/3:DPT_Value_Temp"), float64(21.5), []byte{0x0C, 0x33}},
		{p("1/2/3:DPT_Value_4_Ucount"), uint64(4000000000), []byte{0xEE, 0x6B, 0x28, 0x00}},
		{p("1/2/3:DPT_HVACMode"), float64(2), []byte{2}},
		{p("1/2/3:DPT_HVACMode"), "standby", []byte{2}},
	} {
		got, err := encode(c.p, c.in)
		if err != nil || string(got.Data) != string(c.want) {
			t.Fatalf("%s ← %v: % x, %v", c.p.tag, c.in, got.Data, err)
		}
	}
	sw, _ := pointOf(item("1/2/3:DPT_Switch", pb.WireType_BOOL))
	if sw, _ := encode(sw, true); !sw.Small || string(sw.Data) != "\x01" {
		t.Fatalf("a switch is sent small: %+v", sw)
	}
	for _, c := range []struct {
		p  point
		in any
	}{
		{p("1/2/3:DPT_Value_1_Ucount"), int64(256)},
		{p("1/2/3:DPT_Value_1_Ucount"), int64(-1)},
		{p("1/2/3:DPT_Value_2_Count"), float64(1.5)},
		{p("1/2/3:DPT_Value_2_Count"), int64(40000)},
		{p("1/2/3:DPT_Value_Temp"), "warm"},
		{p("1/2/3:DPT_Value_Temp"), float64(-300)},
	} {
		if _, err := encode(c.p, c.in); err == nil {
			t.Fatalf("%s ← %v was taken", c.p.tag, c.in)
		}
	}
}

func TestConfigNeedsAHost(t *testing.T) {
	c := Config{}
	if err := c.check(); err == nil {
		t.Fatal("no host was taken")
	}
	c = Config{Host: "10.0.0.5"}
	if err := c.check(); err != nil || c.Port != 3671 {
		t.Fatalf("%+v, %v", c, err)
	}
}
