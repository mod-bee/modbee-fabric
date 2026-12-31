// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"strings"
	"testing"

	"github.com/otfabric/go-mms"
)

// An unsigned variable (a PLC's UINT, UDINT, WORD…) arrives as an unsigned Go integer: it is served, not refused.
func TestEncodeUnsignedValues(t *testing.T) {
	for _, v := range []any{uint8(7), uint16(7), uint32(7), uint64(7), int8(7), int16(7), int32(7)} {
		got, err := encode("INT32", "int", v)
		if err != nil {
			t.Fatalf("%T: %v", v, err)
		}
		if i, _ := got.Int64(); i != 7 {
			t.Fatalf("%T: %d", v, i)
		}
	}
	got, err := encode("INT32U", "int", uint64(4_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := got.Uint64(); u != 4_000_000_000 {
		t.Fatalf("INT32U %d", u)
	}
}

// A value that does not fit the attribute's integer type is refused, never cut.
func TestEncodeRefusesOutOfRange(t *testing.T) {
	for _, c := range []struct {
		bType string
		v     any
	}{
		{"INT32", uint64(1 << 31)},
		{"INT32", int64(-1<<31 - 1)},
		{"INT16", 40000},
		{"INT8", -129},
		{"INT8U", 256},
		{"INT32U", int64(-1)},
		{"INT32U", uint64(1 << 32)},
		{"Enum", int64(1 << 31)},
	} {
		if _, err := encode(c.bType, "int", c.v); err == nil {
			t.Errorf("%s %v was taken", c.bType, c.v)
		}
	}
	for _, c := range []struct {
		bType string
		v     any
	}{{"INT32", int64(-1 << 31)}, {"INT32", int64(1<<31 - 1)}, {"INT16U", 65535}, {"INT8", -128}} {
		if _, err := encode(c.bType, "int", c.v); err != nil {
			t.Errorf("%s %v: %v", c.bType, c.v, err)
		}
	}
}

// A double-point control (DPC) on a variable that is not a BOOL: TRUE (on) is written as 2 and FALSE (off) as 1, the
// codes its status reads back as on and off; a BOOL variable takes the BOOLEAN as it is.
func TestDoublePointControl(t *testing.T) {
	for _, c := range []struct {
		ctl      bool
		dataType string
		want     any
	}{{true, "int", int64(2)}, {false, "int", int64(1)}, {true, "float", 2.0}, {false, "float", 1.0}} {
		v, ok := position(mms.NewBoolean(c.ctl), "Dbpos", c.dataType)
		if !ok || v != c.want {
			t.Fatalf("%v into %s: %v %v", c.ctl, c.dataType, v, ok)
		}
		// and it reads back as the same position
		back, err := encode("Dbpos", c.dataType, v)
		if err != nil {
			t.Fatal(err)
		}
		bits, _ := back.BitString()
		if code := bits[0] >> 6; (c.ctl && code != 2) || (!c.ctl && code != 1) {
			t.Fatalf("%v read back as code %d", c.ctl, code)
		}
	}
	if _, ok := position(mms.NewBoolean(true), "Dbpos", "bool"); ok {
		t.Fatal("a BOOL variable took a position code")
	}
	if _, ok := position(mms.NewBoolean(true), "BOOLEAN", "int"); ok {
		t.Fatal("a single-point control was taken as a position")
	}
}

// An on/off tag's live value is 1 or 0: as a position it is on (10) or off (01), not the code 1 or 0.
func TestAnOnOffTagIsAPosition(t *testing.T) {
	for _, c := range []struct {
		dataType string
		v        any
		code     byte
	}{{"bool", 1.0, 2}, {"bool", 0.0, 1}, {"bool", true, 2}, {"bool", false, 1}, {"int", 0.0, 0}, {"int", 1.0, 1}, {"int", 2.0, 2}, {"int", 3.0, 3}} {
		for _, bType := range []string{"Dbpos", "Tcmd"} {
			v, err := encode(bType, c.dataType, c.v)
			if err != nil {
				t.Fatal(err)
			}
			if bits, _ := v.BitString(); bits[0]>>6 != c.code {
				t.Errorf("%s of %s %v is code %d, not %d", bType, c.dataType, c.v, bits[0]>>6, c.code)
			}
		}
	}
}

// The IED is named after its product: the gateway by default, the PLC when its fabric program serves it.
func TestTheProductNamesTheIED(t *testing.T) {
	for _, c := range []struct{ product, want string }{{"", "Edge Gateway"}, {"PLC", "PLC"}} {
		cfg := Config{Version: 1, Source: "map", IEDName: "IED1", Product: c.product, LDs: []LD{{Inst: "LD0"}},
			Points: []Point{{TagID: "a", Path: "a", DataType: "bool", LD: "LD0", LN: "GGIO1", DO: "Ind1", CDC: "SPS"}}}
		text, err := generate(cfg, "1.2.3")
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{`toolID="ModBee ` + c.want + ` 1.2.3"`, `manufacturer="ModBee" type="` + c.want + `"`,
			`<DAI name="model"><Val>` + c.want + `</Val>`} {
			if !strings.Contains(text, s) {
				t.Errorf("product %q: the SCL lacks %s", c.product, s)
			}
		}
	}
}
