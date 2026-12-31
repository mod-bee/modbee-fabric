// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// sunspecDevice serves, at base address 40000 of unit 1, an inverter as go-sunspec encodes it: the common model, a
// three-phase inverter (103), its MPPT trackers (160, two modules), its basic controls (123), the DER AC controls
// (704) and a volt-var curve (705), and a vendor's own model (64900) the gateway has no schema of.
func sunspecDevice(t *testing.T) (*sunspec.Server, string) {
	t.Helper()
	common := (&sunspec.Values{}).Set("Mn", "ModBee").Set("Md", "Rig Inverter").Set("Vr", "1.2").Set("SN", "SN-0042").Set("DA", 1)
	inv := (&sunspec.Values{}).Set("A_SF", -2).Set("A", 12.34).Set("V_SF", -1).Set("PhVphA", 230.5).Set("W_SF", 1).Set("W", 4560).
		Set("Hz_SF", -2).Set("Hz", 50.01).Set("WH_SF", 0).Set("WH", 123456).Set("St", "MPPT").Set("Evt1", []string{"GROUND_FAULT", "DC_OVER_VOLT"}).
		Set("Tmp_SF", 0)
	mppt := (&sunspec.Values{}).Set("DCA_SF", -2).Set("DCV_SF", -1).Set("DCW_SF", 0).Set("DCWH_SF", 0).Set("N", 2)
	mppt.Add("module", (&sunspec.Values{}).Set("ID", 1).Set("IDStr", "east").Set("DCA", 5.5).Set("DCV", 401.2).Set("DCW", 2200).Set("DCSt", "MPPT"))
	mppt.Add("module", (&sunspec.Values{}).Set("ID", 2).Set("IDStr", "west").Set("DCA", 6.25).Set("DCV", 398.7).Set("DCW", 2490).Set("DCSt", "OFF"))
	ctl := (&sunspec.Values{}).Set("WMaxLimPct_SF", -1).Set("WMaxLimPct", 100.0).Set("WMaxLim_Ena", "DISABLED").Set("Conn", "CONNECT")
	ac := (&sunspec.Values{}).Set("PF_SF", -3).Set("PFWInjEna", "ENABLED")
	ac.Add("PFWInj", (&sunspec.Values{}).Set("PF", 0.95).Set("Ext", "OVER_EXCITED"))
	ac.Add("PFWInjRvrt", &sunspec.Values{})
	ac.Add("PFWAbs", &sunspec.Values{})
	ac.Add("PFWAbsRvrt", &sunspec.Values{})
	vv := (&sunspec.Values{}).Set("Ena", "ENABLED").Set("NPt", 2).Set("NCrv", 1).Set("V_SF", -1).Set("DeptRef_SF", 0)
	crv := vv.Add("Crv", (&sunspec.Values{}).Set("ActPt", 2))
	crv.Add("Pt", (&sunspec.Values{}).Set("V", 95.0).Set("Var", 10))
	crv.Add("Pt", (&sunspec.Values{}).Set("V", 105.0).Set("Var", -10))
	srv, err := sunspec.NewServer(&sunspec.ServerOptions{BaseAddress: 40000},
		sunspec.ServerModel{ID: 1, Values: common}, sunspec.ServerModel{ID: 103, Values: inv}, sunspec.ServerModel{ID: 160, Values: mppt},
		sunspec.ServerModel{ID: 123, Values: ctl}, sunspec.ServerModel{ID: 704, Values: ac}, sunspec.ServerModel{ID: 705, Values: vv},
		sunspec.ServerModel{ID: 64900, Registers: []uint16{7, 8, 9}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := gomodbus.NewServer(&gomodbus.ServerConfig{URL: "tcp://127.0.0.1:0", Timeout: 5 * time.Second, MaxClients: 16}, srv)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	return srv, s.Addr().String()
}

func sunspecConfig(addr string) map[string]any {
	return with(hostPort(addr), "sunspec", true)
}

func ss(id uint32, address string, wt pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: wt, BitIndex: -1}
}

func TestSunSpecAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"sunspec:103:W": "sunspec:103:W", "5.sunspec:160/2:module[1].DCW": "5.sunspec:160/2:module[1].DCW", "sunspec:103": "sunspec:103",
		"sunspec:160/1:module": "sunspec:160:module", "sunspec:705:Crv[1].Pt[2].V": "sunspec:705:Crv[1].Pt[2].V", "sunspec:704:PFWInj.PF": "sunspec:704:PFWInj.PF",
	} {
		a, err := ParseAddress(in)
		if err != nil || a.Table != SunSpec || a.String() != want {
			t.Errorf("%s: %v %q, want %q", in, err, a.String(), want)
		}
	}
	for _, bad := range []string{"sunspec:0:W", "sunspec:65535", "sunspec:103:", "sunspec:103:W[0]", "sunspec:103/0:W", "sunspec:103:W.", "sunspec:103:.W",
		"sunspec:103:module[65536].DCW", "sunspec", "sunspec:", "sunspec:103:1W", "256.sunspec:103:W", "sunspec:0103:W", "sunspec:103:W[01]"} {
		if _, err := ParseAddress(bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
	for _, c := range []struct {
		addr string
		wt   pb.WireType
		ok   bool
	}{
		{"sunspec:103:W", pb.WireType_FLOAT64, true}, {"sunspec:103:W", pb.WireType_INT16, false},
		{"sunspec:103:St", pb.WireType_UINT16, true}, {"sunspec:103:St", pb.WireType_STRING, false},
		{"sunspec:103:Evt1", pb.WireType_UINT32, true}, {"sunspec:1:Mn", pb.WireType_STRING, true}, {"sunspec:1:Mn", pb.WireType_UINT16, false},
		{"sunspec:103", pb.WireType_JSON, true}, {"sunspec:103", pb.WireType_FLOAT64, false},
		{"sunspec:160:module", pb.WireType_JSON, true}, {"sunspec:160:module[1]", pb.WireType_JSON, true},
		{"sunspec:160:module[1].DCW", pb.WireType_FLOAT64, true}, {"sunspec:160:module.DCW", pb.WireType_FLOAT64, false},
		{"sunspec:160:module[1].Tmp", pb.WireType_INT16, true}, {"sunspec:103:Nope", pb.WireType_FLOAT64, false},
		{"sunspec:704:PFWInj.PF", pb.WireType_FLOAT64, true}, {"sunspec:704:PFWInj[2].PF", pb.WireType_FLOAT64, false},
		{"sunspec:64900", pb.WireType_JSON, true}, {"sunspec:64900:X", pb.WireType_UINT16, false},
	} {
		_, err := TCP().Validate(ss(1, c.addr, c.wt))
		if (err == nil) != c.ok {
			t.Errorf("%s as %s: %v", c.addr, c.wt, err)
		}
	}
	if _, err := TCP().Validate(withCodec(ss(1, "sunspec:103:W", pb.WireType_FLOAT64), "uint16")); err == nil {
		t.Error("a codec on a SunSpec point")
	}
}

func TestSunSpecReads(t *testing.T) {
	_, addr := sunspecDevice(t)
	items := []*pb.Item{
		ss(1, "sunspec:1:Mn", pb.WireType_STRING), ss(2, "sunspec:103:W", pb.WireType_FLOAT64), ss(3, "sunspec:103:A", pb.WireType_FLOAT64),
		ss(4, "sunspec:103:Hz", pb.WireType_FLOAT32), ss(5, "sunspec:103:St", pb.WireType_UINT16), ss(6, "sunspec:103:Evt1", pb.WireType_UINT32),
		ss(7, "sunspec:160:module[2].DCW", pb.WireType_FLOAT64), ss(8, "sunspec:160:module[2].IDStr", pb.WireType_STRING),
		ss(9, "sunspec:103:VA", pb.WireType_FLOAT64),               // not implemented
		ss(10, "sunspec:160/2:module[1].DCW", pb.WireType_FLOAT64), // no second model 160
		ss(11, "sunspec:160:module[3].DCW", pb.WireType_FLOAT64),   // two modules
		ss(12, "sunspec:64900", pb.WireType_JSON), ss(13, "sunspec:704:PFWInj.PF", pb.WireType_FLOAT64),
		ss(14, "sunspec:705:Crv[1].Pt[2].V", pb.WireType_FLOAT64), ss(15, "sunspec:103:WH", pb.WireType_FLOAT64),
		ss(16, "2.sunspec:103:W", pb.WireType_FLOAT64),         // unit 2 is not this device
		ss(17, "sunspec:160:module[1].Tmp", pb.WireType_INT16), // not implemented
	}
	got := readAll(t, dialTo(t, TCP(), sunspecConfig(addr)), items...)
	want := []any{"ModBee", 4560.0, 12.34, 50.01, uint64(4), uint64(1<<0 | 1<<1), 2490.0, "west", "bad", "bad", "bad",
		`[7,8,9]`, 0.95, 105.0, 123456.0, "bad", "bad"}
	for i := range want {
		g := got[i]
		if s, ok := want[i].(string); ok && strings.HasPrefix(s, "[") {
			js, _ := json.Marshal(g)
			g = string(js)
		}
		if g != want[i] {
			t.Errorf("%s: %v (%T), want %v (%T)", items[i].GetAddress(), got[i], got[i], want[i], want[i])
		}
	}
	// A whole model, a group and a repeating group, as json.
	js := readAll(t, dialTo(t, TCP(), sunspecConfig(addr)), ss(1, "sunspec:160", pb.WireType_JSON), ss(2, "sunspec:160:module", pb.WireType_JSON),
		ss(3, "sunspec:704:PFWInj", pb.WireType_JSON))
	model, _ := js[0].(map[string]any)
	if mods, _ := model["module"].([]any); len(mods) != 2 || model["N"] != 2.0 {
		t.Errorf("model 160 as json: %v", js[0])
	}
	if mods, _ := js[1].([]any); len(mods) != 2 || mods[0].(map[string]any)["IDStr"] != "east" || mods[1].(map[string]any)["DCV"] != 398.7 {
		t.Errorf("module as json: %v", js[1])
	}
	if g, _ := js[2].(map[string]any); g["PF"] != 0.95 || g["Ext"] != 0.0 {
		t.Errorf("PFWInj as json: %v", js[2])
	}
	// SunSpec off: its points are bad, and the rest of the connection reads.
	off := readAll(t, dialTo(t, TCP(), hostPort(addr)), ss(1, "sunspec:103:W", pb.WireType_FLOAT64), ss(2, "holding-register:40001", pb.WireType_UINT16))
	if off[0] != "bad" || off[1] != uint64(0x5375) {
		t.Errorf("SunSpec off: %v", off)
	}
}

func TestSunSpecWrites(t *testing.T) {
	srv, addr := sunspecDevice(t)
	c := dialTo(t, TCP(), sunspecConfig(addr))
	held := func(index int, path string) any {
		dm, err := srv.Model(index)
		if err != nil {
			t.Fatal(err)
		}
		p := dm.PointAt(path)
		if p == nil {
			return nil
		}
		if p.ScaledValue != nil {
			return *p.ScaledValue
		}
		return p.RawValue
	}
	for _, w := range []struct {
		it    *pb.Item
		v     any
		index int
		path  string
		want  any
	}{
		{ss(1, "sunspec:123:WMaxLimPct", pb.WireType_FLOAT64), 75.5, 3, "WMaxLimPct", 75.5},
		{ss(2, "sunspec:123:WMaxLim_Ena", pb.WireType_UINT16), int64(1), 3, "WMaxLim_Ena", uint16(1)},
		{ss(3, "sunspec:123:Conn", pb.WireType_UINT16), "DISCONNECT", 3, "Conn", uint16(0)},
		{ss(4, "sunspec:704:PFWInj.PF", pb.WireType_FLOAT64), 0.9, 4, "PFWInj.PF", 0.9},
		{ss(5, "sunspec:705:Crv[1].Pt[2].V", pb.WireType_FLOAT64), 107.5, 5, "Crv[1].Pt[2].V", 107.5},
	} {
		if st := writeOne(t, c, w.it, w.v); !st.GetOk() {
			t.Errorf("%s: %s", w.it.GetAddress(), st.GetError())
			continue
		}
		if got := held(w.index, w.path); got != w.want {
			t.Errorf("%s: the device holds %v (%T), want %v", w.it.GetAddress(), got, got, w.want)
		}
	}
	// Several points in one write, laid out as the group or model reads; a read-only point stays out, or as it is.
	curve := ss(6, "sunspec:705:Crv[1]", pb.WireType_JSON)
	now := readAll(t, c, curve)[0].(map[string]any)
	pts := now["Pt"].([]any)
	pts[0].(map[string]any)["V"], pts[1].(map[string]any)["V"] = 91.5, 108.5
	for _, w := range []struct {
		it *pb.Item
		v  any
	}{
		{curve, now},
		{ss(7, "sunspec:705:Crv", pb.WireType_JSON), []any{map[string]any{"Pt": []any{nil, map[string]any{"V": 109.5}}}}},
		{ss(8, "sunspec:123", pb.WireType_JSON), map[string]any{"WMaxLimPct": 60.5, "Conn": "CONNECT"}},
	} {
		if st := writeOne(t, c, w.it, w.v); !st.GetOk() {
			t.Errorf("%s: %s", w.it.GetAddress(), st.GetError())
		}
	}
	for path, want := range map[string]float64{"Crv[1].Pt[1].V": 91.5, "Crv[1].Pt[2].V": 109.5} {
		if got := held(5, path); got != want {
			t.Errorf("%s is %v, want %v", path, got, want)
		}
	}
	if pct, conn := held(3, "WMaxLimPct"), held(3, "Conn"); pct != 60.5 || conn != uint16(1) {
		t.Errorf("model 123 holds %v, %v", pct, conn)
	}
	for _, w := range []struct {
		it   *pb.Item
		v    any
		says string
	}{
		{ss(9, "sunspec:123", pb.WireType_JSON), map[string]any{"WMaxLimPct": 10.0, "WMaxLim": 1.0}, "there is no WMaxLim"},
		{ss(9, "sunspec:123", pb.WireType_JSON), map[string]any{"WMaxLimPct": 10.0, "ID": int64(9)}, "ID is read-only"},
		{ss(9, "sunspec:123", pb.WireType_JSON), map[string]any{}, "nothing in it is written"},
		{ss(9, "sunspec:123", pb.WireType_JSON), 1.0, "takes a structure"},
		{ss(9, "sunspec:705:Crv", pb.WireType_JSON), map[string]any{}, "is a list"},
		{ss(9, "sunspec:705:Crv[1]", pb.WireType_JSON), map[string]any{"Pt": []any{nil, nil, map[string]any{"V": 1.0}}}, "the device has no Crv[1].Pt[3].V"},
	} {
		if st := writeOne(t, c, w.it, w.v); st.GetOk() || !strings.Contains(st.GetError(), w.says) {
			t.Errorf("%s = %v: %+v, want %q", w.it.GetAddress(), w.v, st, w.says)
		}
	}
	if pct := held(3, "WMaxLimPct"); pct != 60.5 {
		t.Errorf("a refused structure wrote a part: %v", pct)
	}
	if st := writeOne(t, c, ss(1, "sunspec:123:WMaxLimPct", pb.WireType_FLOAT64), 75.5); !st.GetOk() {
		t.Error(st.GetError())
	}
	for _, it := range []*pb.Item{ss(1, "sunspec:103:W", pb.WireType_FLOAT64), ss(2, "sunspec:123", pb.WireType_JSON),
		ss(3, "sunspec:160/2:module[1].DCW", pb.WireType_FLOAT64)} {
		if st := writeOne(t, c, it, 1.0); st.GetOk() {
			t.Errorf("%s written", it.GetAddress())
		}
	}
	ro := dialTo(t, TCP(), with(sunspecConfig(addr), "readOnly", true))
	if st := writeOne(t, ro, ss(1, "sunspec:123:WMaxLimPct", pb.WireType_FLOAT64), 50.0); st.GetOk() || held(3, "WMaxLimPct") != 75.5 {
		t.Errorf("a read-only connection wrote: %v", st)
	}
	// The value written reads back as the device now holds it.
	if got := readAll(t, c, ss(1, "sunspec:123:WMaxLimPct", pb.WireType_FLOAT64)); got[0] != 75.5 {
		t.Errorf("WMaxLimPct reads %v", got[0])
	}
}

func TestSunSpecBrowseAndDiscover(t *testing.T) {
	_, addr := sunspecDevice(t)
	c := dialTo(t, TCP(), sunspecConfig(addr))
	nodes := map[string]*pb.BrowseNode{}
	browse := func(from string) {
		err := c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{From: from, Depth: 1}, func(n *pb.BrowseNode) error {
			nodes[n.GetAddress()] = n
			if n.GetReadable() {
				if _, err := TCP().Validate(ss(1, n.GetAddress(), n.GetWireType())); err != nil {
					t.Errorf("browse lists %s as %s: %v", n.GetAddress(), n.GetWireType(), err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, from := range []string{"", "sunspec", "sunspec:103", "sunspec:160", "sunspec:160:module", "sunspec:160:module[2]", "sunspec:704", "sunspec:704:PFWInj"} {
		browse(from)
	}
	if n := nodes["sunspec"]; n == nil || !strings.Contains(n.GetDescription(), "ModBee Rig Inverter") {
		t.Fatalf("no SunSpec root: %v", n)
	}
	for _, want := range []string{"sunspec:1", "sunspec:103", "sunspec:160", "sunspec:123", "sunspec:704", "sunspec:705", "sunspec:64900",
		"sunspec:160:module", "sunspec:160:module[1]", "sunspec:160:module[2]", "sunspec:160:module[2].DCW", "sunspec:704:PFWInj", "sunspec:704:PFWInj.PF"} {
		if nodes[want] == nil {
			t.Errorf("browse lacks %s", want)
		}
	}
	if w := nodes["sunspec:103:W"]; w == nil || w.GetUnit() != "W" || w.GetWireType() != pb.WireType_FLOAT64 || w.GetWritable() || !strings.Contains(w.GetDescription(), "4560") {
		t.Errorf("103 W: %v", w)
	}
	if st := nodes["sunspec:103:St"]; st == nil || st.GetValueTexts().GetMode() != "value" || len(st.GetValueTexts().GetEntries()) < 8 {
		t.Errorf("103 St: %v", st)
	}
	if ev := nodes["sunspec:103:Evt1"]; ev == nil || ev.GetValueTexts().GetMode() != "bits" {
		t.Errorf("103 Evt1: %v", ev)
	}
	if pf := nodes["sunspec:704:PFWInj.PF"]; pf == nil || !pf.GetWritable() {
		t.Errorf("704 PFWInj.PF: %v", pf)
	}
	if v := nodes["sunspec:64900"]; v == nil || v.GetWireType() != pb.WireType_JSON || v.GetHasChildren() {
		t.Errorf("a vendor model: %v", v)
	}
	// Without SunSpec the device's models are not listed.
	plain := map[string]bool{}
	err := dialTo(t, TCP(), hostPort(addr)).(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{Depth: 1}, func(n *pb.BrowseNode) error {
		plain[n.GetAddress()] = true
		return nil
	})
	if err != nil || plain["sunspec"] {
		t.Errorf("SunSpec off lists %v, %v", plain, err)
	}

	var found []map[string]any
	var names []string
	cfg, _ := json.Marshal(with(hostPort(addr), "unitFrom", 1, "unitTo", 2, "timeoutMs", 300))
	err = TCP().Discover(context.Background(), &pb.DiscoverRequest{Type: "modbus-tcp", ConfigJson: string(cfg)}, func(d *pb.DiscoveredDevice) error {
		var m map[string]any
		_ = json.Unmarshal([]byte(d.GetConfigJson()), &m)
		found = append(found, m)
		names = append(names, d.GetName())
		return nil
	})
	if err != nil || len(found) != 1 || found[0]["sunspec"] != true || found[0]["sunspecBase"] != "40000" || found[0]["findSunspec"] != nil ||
		names[0] != "ModBee Rig Inverter 1.2 serial SN-0042 (unit 1)" {
		t.Fatalf("found %v %v, %v", names, found, err)
	}
	cfg, _ = json.Marshal(with(hostPort(addr), "unitFrom", 1, "unitTo", 1, "timeoutMs", 300, "findSunspec", false))
	err = TCP().Discover(context.Background(), &pb.DiscoverRequest{Type: "modbus-tcp", ConfigJson: string(cfg)}, func(d *pb.DiscoveredDevice) error {
		if strings.Contains(d.GetConfigJson(), "sunspec") {
			t.Errorf("not asked for SunSpec, found %s", d.GetConfigJson())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	id, err := c.Identity(context.Background())
	if err != nil || !strings.Contains(id, "SunSpec at 40000, 7 models: ModBee Rig Inverter 1.2 serial SN-0042") {
		t.Errorf("identity %q, %v", id, err)
	}
}

// Where a connection looks for the marker, and in which registers.
func TestSunSpecSettings(t *testing.T) {
	_, addr := sunspecDevice(t)
	for _, c := range []struct {
		cfg map[string]any
		ok  bool
	}{
		{with(sunspecConfig(addr), "sunspecBase", "40000"), true},
		{with(sunspecConfig(addr), "sunspecBase", "search"), true},
		{with(sunspecConfig(addr), "sunspecBase", "50000"), false},
		{with(sunspecConfig(addr), "sunspecRegisters", "input"), false},
		{with(sunspecConfig(addr), "sunspecMaxModels", 2), true}, // the chain is cut short: model 103 is the second
	} {
		got := readAll(t, dialTo(t, TCP(), c.cfg), ss(1, "sunspec:103:W", pb.WireType_FLOAT64))
		if (got[0] == 4560.0) != c.ok {
			t.Errorf("%v: %v", c.cfg, got[0])
		}
	}
	js, _ := json.Marshal(with(sunspecConfig(addr), "sunspecBase", "12345"))
	if _, err := TCP().Dial(context.Background(), string(js)); err == nil {
		t.Error("base 12345 dialled")
	}
}
