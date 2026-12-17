// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-knx/dpt"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Group values as the KNX Standard 3.7.2 lays them out (the APDU's six-bit byte first, then the data), with what the
// gateway reads and writes them as: the encoding is the standard's.
var spec = []struct {
	address string
	wire    pb.WireType
	payload []byte
	value   any
}{
	{"1/1/1:DPT_Date", pb.WireType_STRING, []byte{0x00, 0x1C, 0x0A, 0x1A}, "2026-10-28"},
	{"1/1/1:DPT_Date", pb.WireType_STRING, []byte{0x00, 0x1F, 0x0C, 0x63}, "1999-12-31"},
	{"1/1/1:DPT_TimeOfDay", pb.WireType_STRING, []byte{0x00, 0x76, 0x23, 0x0A}, "Wed 22:35:10"},
	{"1/1/1:DPT_TimeOfDay", pb.WireType_STRING, []byte{0x00, 0x07, 0x00, 0x00}, "07:00:00"},
	// 19.001: year - 1900, month, day, weekday and hour, minutes, seconds, then the flags (no working day known)
	{"1/1/1:DPT_DateTime", pb.WireType_STRING, []byte{0x00, 0x7E, 0x0A, 0x1C, 0x76, 0x23, 0x0A, 0x20, 0x00}, "2026-10-28T22:35:10"},
	{"1/1/1:DPT_Colour_RGB", pb.WireType_JSON, []byte{0x00, 0xFF, 0x80, 0x01}, map[string]any{"r": 255.0, "g": 128.0, "b": 1.0}},
	{"1/1/1:DPT_Colour_HSV", pb.WireType_JSON, []byte{0x00, 0x33, 0x33, 0xFF}, map[string]any{"h": 72.0, "s": 20.0, "v": 100.0}},
	{"1/1/1:DPT_Scaling", pb.WireType_FLOAT32, []byte{0x00, 0x33}, 20.0},
	{"1/1/1:DPT_Angle", pb.WireType_FLOAT32, []byte{0x00, 0x33}, 72.0},
	{"1/1/1:DPT_Switch", pb.WireType_BOOL, []byte{0x01}, true},
	{"1/1/1:DPT_HVACMode", pb.WireType_UINT8, []byte{0x00, 0x02}, 2.0},
	{"1/1/1:DPT_HVACMode", pb.WireType_STRING, []byte{0x00, 0x02}, "standby"},
	{"1/1/1:DPT_StatusGen", pb.WireType_UINT8, []byte{0x00, 0x05}, 5.0},
	{"1/1/1:DPT_Colour_RGBW", pb.WireType_JSON, []byte{0x00, 0xFF, 0x33, 0x00, 0x66, 0x00, 0x0D}, map[string]any{"r": 255.0, "g": 51.0,
		"b": 0.0, "w": 102.0, "validR": true, "validG": true, "validB": false, "validW": true}},
	// 206.100: a delay, then an enumeration's code inside the structure
	{"1/1/1:DPT_HVACModeNext", pb.WireType_JSON, []byte{0x00, 0x00, 0x0A, 0x02}, map[string]any{"delay": 10.0, "mode": 2.0}},
}

// data is a payload's group bytes as go-knx takes them: the six-bit byte alone for a small type, else what follows it.
func data(p point, payload []byte) []byte {
	if p.t.Small() {
		return payload[:1]
	}
	return payload[1:]
}

func TestTheStandardsEncodingBothWays(t *testing.T) {
	for _, c := range spec {
		p, err := pointOf(&pb.Item{Address: c.address, WireType: c.wire, BitIndex: -1})
		if err != nil {
			t.Fatalf("%s: %v", c.address, err)
		}
		got, err := valueOf(p, data(p, c.payload), c.wire)
		if err != nil {
			t.Fatalf("%s: %v", c.address, err)
		}
		if a, b := jsonOf(got), jsonOf(c.value); a != b {
			t.Fatalf("%s % x read %s, not %s", c.address, c.payload, a, b)
		}
		out, err := encode(p, c.value)
		if err != nil {
			t.Fatalf("%s ← %v: %v", c.address, c.value, err)
		}
		want := data(p, c.payload)
		if p.kind == kindDateTime && time.Date(2026, 10, 28, 22, 35, 10, 0, time.Local).IsDST() {
			// 19.001's summer-time flag (SUTI) follows the gateway's own zone
			want = append([]byte(nil), want...)
			want[6] |= 0x01
		}
		if !bytes.Equal(out.Data, want) || out.Small != p.t.Small() {
			t.Fatalf("%s ← %v wrote % x, not % x", c.address, c.value, out.Data, want)
		}
	}
}

func jsonOf(v any) string {
	if f, ok := v.(float64); ok {
		v = float32(f)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestDatesAndStructuresReadAsTheirWireTypes(t *testing.T) {
	for _, c := range []struct {
		address string
		takes   []pb.WireType
		refuses []pb.WireType
	}{
		{"1/1/1:DPT_Date", []pb.WireType{pb.WireType_DATETIME, pb.WireType_STRING, pb.WireType_JSON}, []pb.WireType{pb.WireType_INT32}},
		{"1/1/1:DPT_TimeOfDay", []pb.WireType{pb.WireType_STRING, pb.WireType_JSON}, []pb.WireType{pb.WireType_DATETIME}},
		{"1/1/1:DPT_DateTime", []pb.WireType{pb.WireType_DATETIME, pb.WireType_STRING, pb.WireType_JSON}, []pb.WireType{pb.WireType_FLOAT64}},
		{"1/1/1:DPT_Colour_RGB", []pb.WireType{pb.WireType_JSON}, []pb.WireType{pb.WireType_STRING, pb.WireType_UINT32}},
		{"1/1/1:DPT_Value_Temp", []pb.WireType{pb.WireType_FLOAT32}, []pb.WireType{pb.WireType_JSON}},
	} {
		for _, w := range c.takes {
			if _, err := pointOf(&pb.Item{Address: c.address, WireType: w, BitIndex: -1}); err != nil {
				t.Fatalf("%s as %s: %v", c.address, w, err)
			}
		}
		for _, w := range c.refuses {
			if _, err := pointOf(&pb.Item{Address: c.address, WireType: w, BitIndex: -1}); err == nil {
				t.Fatalf("%s as %s was taken", c.address, w)
			}
		}
	}
	if _, err := pointOf(&pb.Item{Address: "1/1/1:DATE_AND_TIME", WireType: pb.WireType_DATETIME, BitIndex: -1}); err == nil {
		t.Fatal("the IEC 61131 DATE_AND_TIME was taken as a KNX type")
	}
}

func TestADateTimeIsTheGatewaysLocalTime(t *testing.T) {
	p, _ := pointOf(&pb.Item{Address: "1/1/1:DPT_DateTime", WireType: pb.WireType_DATETIME, BitIndex: -1})
	got, err := valueOf(p, []byte{0x7E, 0x0A, 0x1C, 0x76, 0x23, 0x0A, 0x20, 0x00}, pb.WireType_DATETIME)
	want := time.Date(2026, 10, 28, 22, 35, 10, 0, time.Local).Format(time.RFC3339)
	if err != nil || got != want {
		t.Fatalf("%v %v, not %s", got, err, want)
	}
	// The clock's own "not valid" flags: no value.
	if _, err := valueOf(p, []byte{0x7E, 0x0A, 0x1C, 0x76, 0x23, 0x0A, 0x80, 0x00}, pb.WireType_DATETIME); err == nil {
		t.Fatal("a clock reporting a fault read as a value")
	}
	// Written as milliseconds: the same local wall time.
	w, err := typed(p, float64(time.Date(2026, 10, 28, 22, 35, 10, 0, time.Local).UnixMilli()))
	if err != nil {
		t.Fatal(err)
	}
	if s := w.(dpt.DateTime); s.Hour != 22 || s.Weekday != 3 {
		t.Fatalf("%+v", s)
	}
}

func TestAStructureIsWrittenWhole(t *testing.T) {
	p, _ := pointOf(&pb.Item{Address: "1/1/1:DPT_Colour_RGB", WireType: pb.WireType_JSON, BitIndex: -1})
	for _, bad := range []any{map[string]any{"r": 1.0, "g": 2.0}, map[string]any{"r": 1.0, "g": 2.0, "b": 3.0, "w": 4.0},
		map[string]any{"r": 256.0, "g": 2.0, "b": 3.0}, "red"} {
		if _, err := typed(p, bad); err == nil {
			t.Fatalf("%v was taken", bad)
		}
	}
	tod, _ := pointOf(&pb.Item{Address: "1/1/1:DPT_TimeOfDay", WireType: pb.WireType_STRING, BitIndex: -1})
	for _, bad := range []any{"24:00:00", "Wednesday 10:00", "10"} {
		if _, err := typed(tod, bad); err == nil {
			t.Fatalf("%v was taken as a time of day", bad)
		}
	}
	date, _ := pointOf(&pb.Item{Address: "1/1/1:DPT_Date", WireType: pb.WireType_STRING, BitIndex: -1})
	if _, err := typed(date, "2090-01-01"); err == nil {
		t.Fatal("2090 was taken as a KNX date")
	}
}

// A structure's fields are go-knx's, in lowerCamel; one inside another is an object of its own.
func TestNestedStructuresAndTheirNames(t *testing.T) {
	if lowerCamel("R") != "r" || lowerCamel("ValidR") != "validR" || lowerCamel("LDTR") != "ldtr" || lowerCamel("HSVValue") != "hsvValue" {
		t.Fatal("lowerCamel")
	}
	p, err := pointOf(&pb.Item{Address: "1/1/1:DPT_Relative_Control_RGB", WireType: pb.WireType_JSON, BitIndex: -1})
	if err != nil {
		t.Fatal(err)
	}
	step := map[string]any{"increase": true, "stepCode": 3.0}
	obj := map[string]any{"r": step, "g": step, "b": map[string]any{"increase": false, "stepCode": 0.0}}
	gv, err := encode(p, obj)
	if err != nil {
		t.Fatal(err)
	}
	back, err := valueOf(p, gv.Data, pb.WireType_JSON)
	if err != nil || jsonOf(back) != jsonOf(obj) {
		t.Fatalf("%s, not %s (%v)", jsonOf(back), jsonOf(obj), err)
	}
	if _, err := encode(p, map[string]any{"r": step, "g": step, "b": 1.0}); err == nil {
		t.Fatal("a number was taken for a structure's structure")
	}
}

// A bit set reads as a number, or as an object of the flags go-knx names (KNX master data), written back whole.
func TestABitSetsNamedFlags(t *testing.T) {
	p, err := pointOf(item("1/2/3:DPT_ForceSign", pb.WireType_JSON))
	if err != nil {
		t.Fatal(err)
	}
	v, err := valueOf(p, []byte{0b1000_0001}, pb.WireType_JSON)
	obj, _ := v.(map[string]any)
	if err != nil || len(obj) != 8 || obj["roomHMax"] != true || obj["forceRequest"] != true || obj["overrun"] != false {
		t.Fatalf("21.100 0b10000001 reads %v, %v", v, err)
	}
	if n, err := valueOf(p, []byte{0b1000_0001}, pb.WireType_UINT8); err != nil || n != uint64(129) {
		t.Fatalf("as a number %v, %v", n, err)
	}
	obj["dhwLegio"] = true
	if gv, err := encode(p, obj); err != nil || string(gv.Data) != "\xA1" {
		t.Fatalf("written back: % x, %v", gv.Data, err)
	}
	delete(obj, "overrun")
	if _, err := encode(p, obj); err == nil || !strings.Contains(err.Error(), "written whole") {
		t.Fatalf("a flag left out: %v", err)
	}
	obj["overrun"], obj["boost"] = false, true
	if _, err := encode(p, obj); err == nil || !strings.Contains(err.Error(), `no flag "boost"`) {
		t.Fatalf("a flag it does not have: %v", err)
	}
	// Reserved bits are not flags; a name that is a sentence is its words; a set value names an unnamed bit.
	m, _ := pointOf(item("1/2/3:DPT_Media", pb.WireType_JSON))
	if v, _ := valueOf(m, []byte{0x00, 0b0010_0010}, pb.WireType_JSON); len(v.(map[string]any)) != 4 || v.(map[string]any)["knxIP"] != true || v.(map[string]any)["tp1"] != true {
		t.Fatalf("22.1000 reads %v", v)
	}
	s, _ := pointOf(item("1/2/3:DPT_SceneInfo", pb.WireType_JSON))
	if v, _ := valueOf(s, []byte{0b0100_0101}, pb.WireType_JSON); len(v.(map[string]any)) != 1 || v.(map[string]any)["sceneIsInactive"] != true {
		t.Fatalf("26.001 reads %v", v)
	}
	if _, err := pointOf(item("1/2/3:DPT_VirtualDryContact", pb.WireType_JSON)); err == nil || !strings.Contains(err.Error(), "no named flags") {
		t.Fatalf("a bit set without named flags as an object: %v", err)
	}
}

// A group value that does not fit the point is refused, never cut or wrapped (plc/value.go's rule): a fraction into an
// integer, a negative into an unsigned. A scaled value is the whole number that was sent when its bytes are that
// number's.
func TestAValueThatDoesNotFitIsRefused(t *testing.T) {
	for _, c := range []struct {
		dpt   string
		sent  any
		wire  pb.WireType
		reads any // nil: refused
	}{
		{"DPT_Value_Temp", 21.7, pb.WireType_INT16, nil},
		{"DPT_Value_Temp", 21.0, pb.WireType_INT16, int64(21)},
		{"DPT_Value_Temp", -4.0, pb.WireType_UINT16, nil},
		{"DPT_Scaling", 50.0, pb.WireType_UINT8, uint64(50)}, // goes out as 128/255, reads back 50.196: it is 50
		{"DPT_Scaling", 90.0, pb.WireType_INT16, int64(90)},
		{"DPT_Value_Temp", 1000.0, pb.WireType_INT32, int64(1000)}, // 1000.32 in the 2-octet float's steps of 0.64
		{"DPT_Scaling", 100.0, pb.WireType_UINT8, uint64(100)},
		{"DPT_Value_2_Count", -5.0, pb.WireType_UINT16, nil},
		{"DPT_Value_2_Count", -5.0, pb.WireType_INT16, int64(-5)},
		{"DPT_Value_2_Count", 5.0, pb.WireType_UINT16, uint64(5)},
		{"DPT_ActiveEnergy_V64", -5.0, pb.WireType_UINT64, nil},
		{"DPT_ActiveEnergy_V64", -5.0, pb.WireType_INT64, int64(-5)},
	} {
		address := "1/1/1:" + c.dpt
		out, err := pointOf(&pb.Item{Address: address, WireType: pb.WireType_FLOAT64, BitIndex: -1})
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		g, err := encode(out, c.sent)
		if err != nil {
			t.Fatalf("%s ← %v: %v", address, c.sent, err)
		}
		p, err := pointOf(&pb.Item{Address: address, WireType: c.wire, BitIndex: -1})
		if err != nil {
			t.Fatalf("%s as %s: %v", address, c.wire, err)
		}
		got, err := valueOf(p, g.Data, c.wire)
		if c.reads == nil {
			if err == nil {
				t.Errorf("%s %v as %s read %v (%T), want refused", c.dpt, c.sent, c.wire, got, got)
			}
		} else if err != nil || got != c.reads {
			t.Errorf("%s %v as %s read %v (%T) %v, want %v", c.dpt, c.sent, c.wire, got, got, err, c.reads)
		}
	}
}
