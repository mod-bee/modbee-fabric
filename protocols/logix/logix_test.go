// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"fmt"
	"strings"
	"testing"

	"github.com/otfabric/go-ethernetip/cip"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAPointBecomesItsLogixAddressOrSaysWhyNot(t *testing.T) {
	it := func(a string, w pb.WireType, n uint32) *pb.Item {
		return &pb.Item{Address: a, WireType: w, Count: n, BitIndex: -1}
	}
	for _, c := range []struct {
		item *pb.Item
		want string
	}{
		{it("Pump1_Speed", pb.WireType_FLOAT32, 1), fmt.Sprintf("Pump1_Speed x1 %v", cip.TypeREAL)},
		{it("Counts[4]", pb.WireType_INT32, 1), fmt.Sprintf("Counts[4] x1 %v", cip.TypeDINT)},
		{it("Counts[4]", pb.WireType_INT32, 8), fmt.Sprintf("Counts[4] x8 %v", cip.TypeDINT)},
		{it("Counts", pb.WireType_INT16, 3), fmt.Sprintf("Counts x3 %v", cip.TypeINT)},
		{it("Recipe.Step", pb.WireType_UINT32, 1), fmt.Sprintf("Recipe.Step x1 %v", cip.TypeUDINT)},
		{it(" Name ", pb.WireType_STRING, 1), fmt.Sprintf("Name x1 %v", cip.TypeSTRING)},
		{it("Lines[2].Pumps[1].Speed", pb.WireType_FLOAT32, 1), fmt.Sprintf("Lines[2].Pumps[1].Speed x1 %v", cip.TypeREAL)},
		{it("Grid[2,3]", pb.WireType_FLOAT32, 4), fmt.Sprintf("Grid[2,3] x4 %v", cip.TypeREAL)},
		{it("Flags.31", pb.WireType_BOOL, 1), fmt.Sprintf("Flags x1 %v", cip.TypeBOOL)},
		{it("Recipe", pb.WireType_JSON, 1), "Recipe x1 type 0x00"},
		{it("Counts[990]", pb.WireType_INT32, 8), fmt.Sprintf("Counts[990] x8 %v", cip.TypeDINT)},
		{it("Program:MainProgram.Level", pb.WireType_FLOAT32, 1), fmt.Sprintf("Program:MainProgram.Level x1 %v", cip.TypeREAL)},
		{it("program:Line2.Recipe.Steps[3]", pb.WireType_INT32, 1), fmt.Sprintf("program:Line2.Recipe.Steps[3] x1 %v", cip.TypeDINT)},
		// An array longer than one answer is read with fragments.
		{it("Big", pb.WireType_FLOAT64, 100), fmt.Sprintf("Big x100 %v", cip.TypeLREAL)},
	} {
		p, err := parse(c.item)
		got := fmt.Sprintf("%s x%d %v", p.tag, p.count, p.typ)
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v (want %q)", c.item.Address, got, err, c.want)
		}
	}
	if _, err := parse(it("Flags.3", pb.WireType_INT32, 2)); err == nil || !strings.Contains(err.Error(), "one bit") {
		t.Errorf("a bit with a count: %v", err)
	}
	for a, why := range map[string]string{
		"Program:.Level":     "not a tag name",
		"Program:Main":       "not a tag name",
		"Counts[3][2]":       "one pair of brackets",
		"Flags.64":           "not a tag name",
		"Flags.3.Bad":        "not a tag name",
		"3Bad":               "not a tag name",
		"Counts[1000000000]": "at most",
	} {
		if _, err := parse(it(a, pb.WireType_INT32, 1)); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v (want %q)", a, err, why)
		}
	}
}

func TestAWrittenValueMustFitItsCIPType(t *testing.T) {
	if v, err := typed(pb.WireType_INT16, int64(-300)); err != nil || v.Type != cip.TypeINT {
		t.Fatalf("int16 -300: %v %v", v, err)
	} else if n, err := v.Int(0); err != nil || n != -300 {
		t.Fatalf("int16 -300 reads back %v %v", n, err)
	}
	if _, err := typed(pb.WireType_INT8, int64(300)); err == nil {
		t.Fatal("300 fitted a SINT")
	}
	if _, err := typed(pb.WireType_UINT16, float64(-1)); err == nil {
		t.Fatal("-1 fitted a UINT")
	}
	if v, err := typed(pb.WireType_FLOAT32, float64(3.5)); err != nil || v.Type != cip.TypeREAL {
		t.Fatalf("REAL 3.5: %v %v", v, err)
	} else if f, _ := v.Float(0); f != 3.5 {
		t.Fatalf("REAL 3.5 reads back %v", f)
	}
	if v, err := typed(pb.WireType_BOOL, true); err != nil || v.Type != cip.TypeBOOL {
		t.Fatalf("BOOL true: %v %v", v, err)
	} else if b, _ := v.Bool(0); !b {
		t.Fatal("BOOL true reads back false")
	}
	if _, err := typed(pb.WireType_STRING, strings.Repeat("x", 83)); err == nil {
		t.Fatal("83 characters fitted a STRING")
	}
}

func TestTheRouteToTheController(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{}, "1,0"},
		{Config{Path: "1, 3"}, "1,3"},
		{Config{Path: "1,4,2,192.168.1.20,1,0"}, "1,4,2,192.168.1.20,1,0"},
		{Config{Path: "2,5"}, "2,5"},
		{Config{Controller: "micro800", Path: "1,0"}, ""},
		{Config{Controller: "device"}, ""},
		{Config{Controller: "device", Path: "1,3"}, "1,3"},
	} {
		if got, err := c.cfg.route(); err != nil || got != c.want {
			t.Errorf("%+v: %q, %v (want %q)", c.cfg, got, err, c.want)
		}
	}
	for _, cfg := range []Config{{Path: "1"}, {Path: "0,1"}, {Path: "1,x"}, {Path: "15,0"}, {Controller: "slc500"}, {Controller: "device", Path: "1"}} {
		if _, err := cfg.route(); err == nil {
			t.Errorf("%+v was taken as a route", cfg)
		}
	}
}

// A route path is CIP port segments: each pair a port and its link (a slot, a node or an IP address).
func TestARouteIsPortSegments(t *testing.T) {
	for route, want := range map[string]string{"1,0": "1/0", "2,5": "2/5", "1,4,2,192.168.1.20,1,0": "1/4,2/192.168.1.20,1/0"} {
		got, err := portSegments(route)
		ref, rerr := cip.ParseRoute(want)
		if err != nil || rerr != nil || got.String() != ref.String() {
			t.Errorf("%s: %v, %v (want %v)", route, got, err, ref)
		}
	}
	if p, err := portSegments(""); err != nil || p != nil {
		t.Errorf("no route: %v, %v", p, err)
	}
}

func TestAttributeAndIOAddresses(t *testing.T) {
	it := func(a string, w pb.WireType, n uint32) *pb.Item {
		return &pb.Item{Address: a, WireType: w, Count: n, BitIndex: -1}
	}
	for _, c := range []struct {
		item *pb.Item
		want string
	}{
		{it("@1/1/7", pb.WireType_STRING, 1), "attr @1/1/7"},
		{it("@0x0F/12/1", pb.WireType_UINT16, 1), "attr @15/12/1"},
		{it("@4/100", pb.WireType_BYTES, 32), "attr @4/100"},
		{it("@1/0/1", pb.WireType_UINT16, 1), "attr @1/0/1"},
		{it("I:0", pb.WireType_INT16, 4), "io in 0 bit -1 run false"},
		{it("o:12.15", pb.WireType_BOOL, 1), "io out 12 bit 15 run false"},
		{it("O:run", pb.WireType_BOOL, 1), "io out 0 bit -1 run true"},
		{&pb.Item{Address: "I:3", WireType: pb.WireType_BOOL, BitIndex: 6}, "io in 3 bit 6 run false"},
	} {
		p, err := parse(c.item)
		var got string
		switch p.kind {
		case kindAttr:
			got = "attr " + p.String()
		case kindIO:
			got = fmt.Sprintf("io %s %d bit %d run %v", map[bool]string{true: "out", false: "in"}[p.output], p.offset, p.bit, p.run)
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v (want %q)", c.item.Address, got, err, c.want)
		}
	}
	for a, why := range map[string]string{
		"@0/1/1":        "a class is 1 to 65535",
		"@1/1/0":        "an attribute is 1 to 65535",
		"@1/4294967296": "at most 4294967295",
		"@1":            "not a CIP attribute",
		"I:65536":       "at most 65535",
		"O:1.64":        "a bit is 0 to 63",
	} {
		if _, err := parse(it(a, pb.WireType_UINT16, 1)); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v (want %q)", a, err, why)
		}
	}
	if _, err := parse(it("I:run", pb.WireType_STRING, 1)); err == nil {
		t.Error("the run flag read as text")
	}
	if _, err := parse(it("I:0", pb.WireType_STRING, 1)); err == nil {
		t.Error("an image read as text")
	}
}
