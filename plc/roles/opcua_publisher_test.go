// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/plc"
)

func pubNode(settings string, rows ...string) *plc.Node {
	n := &plc.Node{ID: "p", Type: "opcua-publisher", Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{}}
	for _, r := range rows {
		n.Lists["fields"] = append(n.Lists["fields"], json.RawMessage(r))
	}
	return n
}

func TestPublisherSettings(t *testing.T) {
	row := func(name, typ, field string) string {
		return `{"variable":{"v":1,"name":"` + name + `","type":"` + typ + `","addr":0},"name":"` + field + `"}`
	}
	set, fields, vars, w, err := pubConfig(pubNode(`{"address":"opc.udp://224.0.0.22:4840"}`, row("Flag", "BOOL", ""), row("Txt", "STRING", "Status")))
	if err != nil {
		t.Fatal(err)
	}
	if set.Mapping != "uadp" || set.WriterGroupID != 1 || set.DataSetWriterID != 1 || set.DataSetName != "PLC" || set.IntervalMs != 1000 {
		t.Fatalf("defaults: %+v", set)
	}
	if len(fields) != 2 || fields[0].name != "Flag" || fields[1].name != "Status" || len(vars) != 2 || len(w) != 0 {
		t.Fatalf("fields %+v vars %+v writable %v", fields, vars, w)
	}
	for _, c := range []struct{ settings, want string }{
		{`{"address":"http://x"}`, "not an address"},
		{`{"address":"mqtt://broker:1883"}`, "topic"},
		{`{"address":"opc.udp://h:4840","mapping":"xml"}`, "mapping"},
		{`{"address":"opc.udp://h:4840","writerGroupId":70000}`, "WriterGroupId"},
	} {
		if _, _, _, _, err := pubConfig(pubNode(c.settings, row("Flag", "BOOL", ""))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.settings, err, c.want)
		}
	}
	if _, _, _, _, err := pubConfig(pubNode(`{"address":"opc.udp://h:4840"}`, row("A", "BOOL", "X"), row("B", "INT", "X"))); err == nil || !strings.Contains(err.Error(), "two fields") {
		t.Errorf("a field name twice: %v", err)
	}
	if _, _, _, _, err := pubConfig(pubNode(`{"address":"opc.udp://h:4840"}`)); err == nil || !strings.Contains(err.Error(), "no fields") {
		t.Errorf("no rows: %v", err)
	}
}

func TestPublisherID(t *testing.T) {
	for in, want := range map[string]any{"": uint16(1), "2345": uint16(2345), "65535": uint16(65535), "65536": uint64(65536), "line3-plc": "line3-plc"} {
		if got := pubPublisherID(in); got != want {
			t.Errorf("%q: %#v, want %#v", in, got, want)
		}
	}
}
