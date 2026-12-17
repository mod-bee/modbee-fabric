// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7server

import (
	"net"
	"strings"
	"testing"

	"github.com/otfabric/go-s7comm/server"
)

func pt(id, addr, wire string) Point {
	return Point{TagID: id, Address: addr, WireType: wire, Path: id, DataType: "int"}
}

func TestCompile_RefusesWhatCannotBeServed(t *testing.T) {
	for name, tc := range map[string]struct {
		points []Point
		want   string
	}{
		"overlapping words":     {[]Point{pt("a", "%DB1.DBD0", "int32"), pt("b", "%DB1.DBW2", "int16")}, "b overlaps a"},
		"a bit inside a word":   {[]Point{pt("a", "%MW0", "int16"), pt("b", "%M1.3", "bool")}, "b overlaps a"},
		"one bit twice":         {[]Point{pt("a", "%M0.3", "bool"), pt("b", "%M0.3", "bool")}, "overlaps"},
		"peripheral I/O":        {[]Point{pt("a", "%PIW256", "int16")}, "peripheral"},
		"a CPU point":           {[]Point{pt("a", "CPU:STATE", "string")}, "CPU's own point"},
		"not an address":        {[]Point{pt("a", "DB1.W0", "int16")}, "not an S7 address"},
		"a bool with no bit":    {[]Point{pt("a", "%MB0", "bool")}, "bit address"},
		"a text with no length": {[]Point{{TagID: "a", Address: "%DB1.DBB0", WireType: "string", S7Type: "STRING", Path: "a"}}, "declared length"},
		"a writable input":      {[]Point{{TagID: "a", Address: "%IW0", WireType: "int16", Writable: true, Path: "a"}}, "read only on the wire"},
		"a writable counter":    {[]Point{{TagID: "a", Address: "%C1", WireType: "int16", Writable: true, Path: "a"}}, "read only on the wire"},
		"a bad allowlist entry": {nil, "not an address"},
	} {
		cfg := Config{Points: tc.points}
		if tc.points == nil {
			cfg.Allow = []string{"10.0.0.0/99"}
		}
		_, err := compile(cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestCompile_LaysOutAreasAndFindsPoints(t *testing.T) {
	c, err := compile(Config{Allow: []string{"10.0.0.0/24", "192.168.1.5"}, Points: []Point{
		pt("a", "%DB3.DBW10", "int16"), pt("b", "%M2.0", "bool"), pt("c", "%M2.5", "bool"), pt("d", "%DB3.DBD0", "float32"),
		pt("e", "%T4", "int32"), pt("f", "%VW20", "uint16"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[areaKey]int{{area: server.AreaDB, db: 3}: 12, {area: server.AreaMerkers}: 3, {area: server.AreaTimers}: 10, {area: server.AreaDB, db: 1}: 22}
	for k, n := range want {
		if c.areas[k] != n {
			t.Errorf("%s size %d, want %d", k, c.areas[k], n)
		}
	}
	ids := func(ps []*placed) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.TagID)
		}
		return strings.Join(out, ",")
	}
	db3 := areaKey{area: server.AreaDB, db: 3}
	m := areaKey{area: server.AreaMerkers}
	for name, tc := range map[string]struct {
		got, want string
	}{
		"DB3 bytes 0..11": {ids(c.touched(db3, 0, 12, -1)), "d,a"},
		"DB3 bytes 4..9":  {ids(c.touched(db3, 4, 6, -1)), ""},
		"DB3 byte 11":     {ids(c.touched(db3, 11, 1, -1)), "a"},
		"MB2":             {ids(c.touched(m, 2, 1, -1)), "b,c"},
		"M2.5":            {ids(c.touched(m, 2, 1, 5)), "c"},
		"M2.1":            {ids(c.touched(m, 2, 1, 1)), ""},
		"a word over MB1": {ids(c.touched(m, 1, 2, -1)), "b,c"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %q, want %q", name, tc.got, tc.want)
		}
	}
	for addr, want := range map[string]bool{"10.0.0.7": true, "192.168.1.5": true, "192.168.1.6": false} {
		if got := c.allowed(&net.TCPAddr{IP: net.ParseIP(addr)}); got != want {
			t.Errorf("allowed(%s) = %v", addr, got)
		}
	}
}
