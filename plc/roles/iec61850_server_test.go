// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	"github.com/mod-bee/modbee-fabric/plc"
)

// testEnv is the host as a role sees it: the program's values, every write into it, the files made.
type testEnv struct {
	mu     sync.Mutex
	dir    string
	vals   map[int]any
	writes []any
	files  map[string][]byte
	t      *testing.T
}

func (e *testEnv) Write(v int, value any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.writes = append(e.writes, fmt.Sprintf("%d=%v", v, value))
	return nil
}
func (e *testEnv) Value(v int) (any, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x, ok := e.vals[v]
	return x, ok
}
func (e *testEnv) Var(int) (plc.Var, bool) { return plc.Var{}, false }
func (e *testEnv) Logf(f string, a ...any) { e.t.Logf(f, a...) }
func (e *testEnv) Dir() string             { return e.dir }
func (e *testEnv) Home() string            { return "" }
func (e *testEnv) File(n string, b []byte) error {
	e.mu.Lock()
	e.files[n] = b
	e.mu.Unlock()
	return nil
}
func (e *testEnv) taken() []any {
	e.mu.Lock()
	defer e.mu.Unlock()
	w := e.writes
	e.writes = nil
	return w
}

func iedRow(v int, name, typ, object, cdc, ctl string) string {
	return fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":%q,"addr":0},"object":%q,"cdc":%q,"ctlModel":%q,"comment":"c %s"}`, v, name, typ, object, cdc, ctl, name)
}

func iedNode(settings string, rows ...string) *plc.Node {
	n := &plc.Node{ID: "ied", Type: "iec61850-server", Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{}}
	for _, r := range rows {
		n.Lists["points"] = append(n.Lists["points"], json.RawMessage(r))
	}
	return n
}

func TestIEC61850Config(t *testing.T) {
	set, cfg, vars, w, err := iec61850Config(iedNode(`{}`,
		iedRow(1, "Run", "BOOL", "GGIO1.Ind1", "auto", ""),
		iedRow(2, "Count", "DINT", "GGIO1.IntIn1", "", ""),
		iedRow(3, "Flow", "REAL", "MMXU1.TotW", "auto", ""),
		iedRow(4, "Pump", "BOOL", "GGIO1.SPCSO1", "SPC", ""),
		iedRow(5, "Limit", "INT", "GGIO1.SetInt1", "ING", ""),
		iedRow(6, "Brk", "BOOL", "Q0XCBR1.Pos", "DPC", "sbo-enhanced")))
	if err != nil {
		t.Fatal(err)
	}
	if set.Port != 102 || cfg.IEDName != "PLC" || len(cfg.LDs) != 1 || cfg.LDs[0].Inst != "LD0" || cfg.Source != "map" {
		t.Fatalf("defaults: %+v %+v", set, cfg)
	}
	want := map[string]string{"Run": "SPS", "Count": "INS", "Flow": "MV", "Pump": "SPC", "Limit": "ING", "Brk": "DPC"}
	for _, p := range cfg.Points {
		if p.CDC != want[p.TagID] || p.LD != "LD0" || p.Desc != "c "+p.TagID {
			t.Errorf("%s: %+v", p.TagID, p)
		}
	}
	if p := cfg.Points[3]; p.CtlModel != "direct-normal" || p.ReadOnly || p.LN != "GGIO1" || p.DO != "SPCSO1" {
		t.Errorf("a control: %+v", p)
	}
	if p := cfg.Points[5]; p.CtlModel != "sbo-enhanced" || p.LN != "Q0XCBR1" || p.DO != "Pos" {
		t.Errorf("a control with its model: %+v", p)
	}
	if !cfg.Points[0].ReadOnly || cfg.Points[4].ReadOnly {
		t.Errorf("a status is read only, a setting written: %+v %+v", cfg.Points[0], cfg.Points[4])
	}
	if len(vars) != 6 || !w["Pump"] || !w["Limit"] || !w["Brk"] || w["Run"] || w["Flow"] {
		t.Errorf("vars %d writable %v", len(vars), w)
	}
	if len(cfg.DataSets) != 1 || cfg.DataSets[0].Reports != "both" || strings.Join(cfg.DataSets[0].Members, " ") != "GGIO1.Ind1 GGIO1.IntIn1 MMXU1.TotW GGIO1.SPCSO1 Q0XCBR1.Pos" {
		t.Errorf("the data set: %+v", cfg.DataSets)
	}
	_, cfg, _, _, _ = iec61850Config(iedNode(`{"reports":"none","allow":["10.0.0.0/8","192.168.1.2"]}`, iedRow(1, "Run", "BOOL", "GGIO1.Ind1", "", "")))
	if len(cfg.DataSets) != 0 || cfg.AllowedClients != "10.0.0.0/8,192.168.1.2" {
		t.Errorf("no reports, allowed clients: %+v %q", cfg.DataSets, cfg.AllowedClients)
	}
	for _, c := range []struct{ row, want string }{
		{iedRow(1, "Txt", "STRING", "GGIO1.Ind1", "", ""), "STRING"},
		{iedRow(1, "Run", "BOOL", "GGIO1", "", ""), "logical node and a data object"},
		{iedRow(1, "Run", "BOOL", "GGIO1.Ind1.stVal", "", ""), "logical node and a data object"},
		{iedRow(1, "Run", "BOOL", "GGIO1.Ind1", "XYZ", ""), "common data class"},
	} {
		if _, _, _, _, err := iec61850Config(iedNode(`{}`, c.row)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.row, err, c.want)
		}
	}
}

// A client reads the program's values, operates a control and writes a setting into the program; a status is not
// written; the CID file is made.
func TestIEC61850ServerOverMMS(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	env := &testEnv{dir: t.TempDir(), vals: map[int]any{1: true, 3: 12.5}, files: map[string][]byte{}, t: t}
	r := &srvRole{env: env, kind: serverKinds["iec61850-server"], tags: newTags(env)}
	n := iedNode(fmt.Sprintf(`{"port":%d,"iedName":"Test","ldName":"CTRL"}`, port),
		iedRow(1, "Run", "BOOL", "GGIO1.Ind1", "", ""),
		iedRow(3, "Flow", "REAL", "MMXU1.TotW", "", ""),
		iedRow(4, "Pump", "BOOL", "GGIO1.SPCSO1", "SPC", ""),
		iedRow(5, "Limit", "INT", "GGIO1.SetInt1", "ING", ""))
	if err := r.Apply(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := iec.Dial(ctx, fmt.Sprintf("127.0.0.1:%d", port), iec.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	read := func(s string) *mms.Value {
		t.Helper()
		ref, err := iec.ParseRef(s)
		if err != nil {
			t.Fatal(err)
		}
		v, err := c.ReadRaw(ctx, ref)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return v
	}
	ref := func(s string) iec.Ref {
		x, err := iec.ParseRef(s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	if b, _ := read("TestCTRL/GGIO1.Ind1.stVal[ST]").Bool(); !b {
		t.Error("Ind1.stVal is not the program's true")
	}
	if f, _ := read("TestCTRL/MMXU1.TotW.mag.f[MX]").Float64(); f != 12.5 {
		t.Errorf("TotW.mag.f = %v", f)
	}
	r.Changed([]plc.Value{{Var: 3, Value: 20.25}})
	if f, _ := read("TestCTRL/MMXU1.TotW.mag.f[MX]").Float64(); f != 20.25 {
		t.Errorf("TotW.mag.f after a change = %v", f)
	}
	if d, _ := read("TestCTRL/GGIO1.Ind1.d[DC]").VisibleString(); d != "c Run" {
		t.Errorf("Ind1.d = %q, want the comment", d)
	}
	if err := c.Operate(ctx, ref("TestCTRL/GGIO1.SPCSO1"), iec.OperateParams{CtlVal: mms.NewBoolean(true), CtlNum: 1}); err != nil {
		t.Fatalf("operate: %v", err)
	}
	if err := c.Write(ctx, ref("TestCTRL/GGIO1.SetInt1.setVal[SP]"), mms.NewInteger(7)); err != nil {
		t.Fatalf("a setting's write: %v", err)
	}
	if err := c.Write(ctx, ref("TestCTRL/GGIO1.Ind1.stVal[ST]"), mms.NewBoolean(false)); err == nil {
		t.Error("a status was written")
	}
	if w := env.taken(); fmt.Sprint(w) != "[4=true 5=7]" {
		t.Errorf("writes into the program: %v", w)
	}
	st := r.Status().(map[string]any)
	if st["running"] != true || st["ied"] != "Test" || st["writes"] != uint64(2) {
		t.Errorf("status %v", st)
	}
	name, err := r.Act(ctx, "cid")
	if err != nil || name != "iec61850-server.cid" || !strings.Contains(string(env.files[name]), `<IED name="Test"`) {
		t.Errorf("the CID file: %q %v", name, err)
	}
	// a new list on the same port: the model served again
	n.Lists["points"] = n.Lists["points"][:1]
	if err := r.Apply(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if st := r.Status().(map[string]any); st["points"] != float64(1) {
		t.Errorf("after a new list: %v", st)
	}
}
