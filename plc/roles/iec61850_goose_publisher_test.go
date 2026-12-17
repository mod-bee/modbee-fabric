// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-mms"
)

func goNode(settings string, rows ...string) *plc.Node {
	n := &plc.Node{ID: "g", Type: "iec61850-goose-publisher", Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{}}
	for _, r := range rows {
		n.Lists["members"] = append(n.Lists["members"], json.RawMessage(r))
	}
	return n
}

func goRow(v int, name, typ string) string {
	return fmt.Sprintf(`{"variable":{"v":%d,"name":"%s","type":"%s","addr":0}}`, v, name, typ)
}

const goRefs = `"gocbRef":"PLCLD0/LLN0$GO$gcb1","dataSet":"PLCLD0/LLN0$ds1"`

func TestGOOSESettings(t *testing.T) {
	set, cfg, members, vars, w, err := goConfig(goNode(`{`+goRefs+`}`, goRow(1, "Trip", "BOOL"), goRow(2, "P", "REAL")))
	if err != nil {
		t.Fatal(err)
	}
	if set.Interface != "eth0" || cfg.Dst.String() == "" || cfg.AppID != 0x1001 || cfg.ConfRev != 1 || cfg.VLAN != nil ||
		cfg.MinTime != goose.DefaultMinTime || cfg.MaxTime != goose.DefaultMaxTime || cfg.GocbRef != "PLCLD0/LLN0$GO$gcb1" || cfg.DatSet != "PLCLD0/LLN0$ds1" {
		t.Fatalf("defaults: %+v %+v", set, cfg)
	}
	if want, _ := goose.ParseMAC("01-0C-CD-01-00-01"); cfg.Dst != want {
		t.Fatalf("destination %s", cfg.Dst)
	}
	if len(members) != 2 || members[1].typ != plc.REAL || len(vars) != 2 || len(w) != 0 {
		t.Fatalf("members %+v vars %+v writable %v", members, vars, w)
	}
	_, cfg, _, _, _, err = goConfig(goNode(`{`+goRefs+`,"appId":"3FFF","vlanId":10,"vlanPriority":6,"confRev":7,"minTimeMs":4,"maxTimeMs":2000,"destination":"01:0c:cd:01:00:20"}`, goRow(1, "Trip", "BOOL")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AppID != 0x3FFF || cfg.VLAN == nil || cfg.VLAN.ID != 10 || cfg.VLAN.Priority != 6 || cfg.ConfRev != 7 || cfg.MinTime != 4*time.Millisecond || cfg.MaxTime != 2*time.Second || cfg.Dst[5] != 0x20 {
		t.Fatalf("settings: %+v", cfg)
	}
	for _, c := range []struct{ settings, want string }{
		{`{` + goRefs + `,"interface":" "}`, "network interface"},
		{`{` + goRefs + `,"destination":"nope"}`, "not a MAC"},
		{`{` + goRefs + `,"destination":"00-0C-CD-01-00-01"}`, "not a multicast"},
		{`{` + goRefs + `,"appId":"4000"}`, "APPID"},
		{`{` + goRefs + `,"appId":"xyz"}`, "APPID"},
		{`{"dataSet":"PLCLD0/LLN0$ds1"}`, "GoCB"},
		{`{"gocbRef":"PLCLD0/LLN0$GO$gcb1"}`, "data set"},
		{`{` + goRefs + `,"minTimeMs":500,"maxTimeMs":100}`, "longer than"},
		{`{` + goRefs + `,"vlanId":5000}`, "VLAN"},
	} {
		if _, _, _, _, _, err := goConfig(goNode(c.settings, goRow(1, "Trip", "BOOL"))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.settings, err, c.want)
		}
	}
	if _, _, _, _, _, err := goConfig(goNode(`{` + goRefs + `}`)); err == nil || !strings.Contains(err.Error(), "no members") {
		t.Errorf("no rows: %v", err)
	}
}

func TestGOOSEValues(t *testing.T) {
	for _, c := range []struct {
		typ  plc.Type
		in   any
		want *mms.Value
	}{
		{plc.BOOL, true, mms.NewBoolean(true)},
		{plc.INT, int64(-5), mms.NewInteger(-5)},
		{plc.TIME, int64(1500), mms.NewInteger(1500)},
		{plc.TIME, 2 * time.Second, mms.NewInteger(2000)},
		{plc.WORD, uint64(0xBEEF), mms.NewUnsigned(0xBEEF)},
		{plc.REAL, 1.5, mms.NewFloat32(1.5)},
		{plc.LREAL, 2.25, mms.NewFloat64(2.25)},
		{plc.STR, "open", mms.NewVisibleString("open")},
		{plc.DINT, nil, mms.NewInteger(0)},
	} {
		if got := goValueOf(c.typ, c.in); !got.Equal(c.want) {
			t.Errorf("%s %v: %v, want %v", c.typ, c.in, got, c.want)
		}
	}
}

// goEnv is the program as a role sees it: variables with values.
type goEnv struct{ vals map[int]any }

func (e goEnv) Write(int, any) error { return nil }
func (e goEnv) Value(v int) (any, bool) {
	x, ok := e.vals[v]
	return x, ok
}
func (e goEnv) Var(int) (plc.Var, bool)   { return plc.Var{}, false }
func (e goEnv) Logf(string, ...any)       {}
func (e goEnv) Dir() string               { return "" }
func (e goEnv) Home() string              { return "" }
func (e goEnv) File(string, []byte) error { return nil }

func goRecv(t *testing.T, p *goose.HubPort) *goose.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b, err := p.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f, err := goose.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The publisher on an in-memory Ethernet segment: the first state with the program's values, a new state on a change
// (not on the same values again), retransmitted with sqNum counting up.
func TestGOOSEPublishes(t *testing.T) {
	hub := goose.NewHub()
	sub := hub.NewPort(goose.MAC{0x02, 0, 0, 0, 0, 2})
	old := gooseOpen
	gooseOpen = func(string, goose.TransportOptions) (goose.Transport, error) {
		return hub.NewPort(goose.MAC{0x02, 0, 0, 0, 0, 1}), nil
	}
	defer func() { gooseOpen = old }()

	tg := newTags(goEnv{vals: map[int]any{1: true, 2: 1.5}})
	n := goNode(`{`+goRefs+`,"minTimeMs":20,"maxTimeMs":1000}`, goRow(1, "Trip", "BOOL"), goRow(2, "P", "REAL"), goRow(3, "Txt", "STRING"))
	s, vars, w, err := goStart(context.Background(), n, tg, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	tg.set(vars, w)
	s.SetValues(tg.all()) // as the role does after a start: the same values, no new state

	f := goRecv(t, sub)
	if f.AppID != 0x1001 || f.PDU.GocbRef != "PLCLD0/LLN0$GO$gcb1" || f.PDU.DatSet != "PLCLD0/LLN0$ds1" || f.PDU.StNum != 1 || f.PDU.SqNum != 0 || f.PDU.ConfRev != 1 {
		t.Fatalf("first frame: %+v", f.PDU)
	}
	if len(f.PDU.AllData) != 3 || !f.PDU.AllData[0].Equal(mms.NewBoolean(true)) || !f.PDU.AllData[1].Equal(mms.NewFloat32(1.5)) || !f.PDU.AllData[2].Equal(mms.NewVisibleString("")) {
		t.Fatalf("first values: %v", f.PDU.AllData)
	}

	s.SetValues([]northbound.Value{{ID: "Trip", V: false}})
	for {
		f = goRecv(t, sub)
		if f.PDU.StNum == 2 {
			break
		}
	}
	if f.PDU.SqNum != 0 || !f.PDU.AllData[0].Equal(mms.NewBoolean(false)) {
		t.Fatalf("the change: %+v", f.PDU)
	}
	if f = goRecv(t, sub); f.PDU.StNum != 2 || f.PDU.SqNum != 1 {
		t.Fatalf("the retransmission: stNum %d sqNum %d", f.PDU.StNum, f.PDU.SqNum)
	}
	s.SetValues([]northbound.Value{{ID: "Trip", V: false}})
	if st := s.(*goServing).pub.State(); st.StNum != 2 {
		t.Fatalf("the same value again made state %d", st.StNum)
	}
	v := s.view().(goView)
	if v.State != "publishing" || v.Sent < 3 || v.StNum != 2 || v.Members != 3 {
		t.Fatalf("view: %+v", v)
	}
}

func TestGOOSEPermission(t *testing.T) {
	old := gooseOpen
	gooseOpen = func(string, goose.TransportOptions) (goose.Transport, error) {
		return nil, fmt.Errorf("socket: %w", goose.ErrPermission)
	}
	defer func() { gooseOpen = old }()
	_, _, _, err := goStart(context.Background(), goNode(`{`+goRefs+`}`, goRow(1, "Trip", "BOOL")), newTags(goEnv{}), func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "CAP_NET_RAW") || !strings.Contains(err.Error(), "eth0") {
		t.Fatalf("%v", err)
	}
}
