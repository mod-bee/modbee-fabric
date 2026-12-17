// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	knxclient "github.com/otfabric/go-knx/client"
	"github.com/otfabric/go-knx/tunnel"

	"github.com/mod-bee/modbee-fabric/plc"
)

// knxEnv is the program as a role sees it: its values by variable, and what was written into it.
type knxEnv struct {
	t      *testing.T
	mu     sync.Mutex
	values map[int]any
	wrote  map[int]any
}

func (e *knxEnv) Write(v int, value any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.wrote[v] = value
	return nil
}

func (e *knxEnv) Value(v int) (any, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x, ok := e.values[v]
	return x, ok
}

func (e *knxEnv) written(v int) (any, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x, ok := e.wrote[v]
	return x, ok
}

func (e *knxEnv) Var(int) (plc.Var, bool)   { return plc.Var{}, false }
func (e *knxEnv) Logf(f string, a ...any)   { e.t.Logf(f, a...) }
func (e *knxEnv) Dir() string               { return "" }
func (e *knxEnv) Home() string              { return "" }
func (e *knxEnv) File(string, []byte) error { return nil }

func knxRowJSON(v int, name, typ, ga, dpt, flags string) string {
	return `{"variable":{"v":` + string(rune('0'+v)) + `,"name":"` + name + `","type":"` + typ + `","addr":0},"groupAddress":"` + ga +
		`","dpt":"` + dpt + `"` + flags + `}`
}

func knxNode(settings string, rows ...string) *plc.Node {
	n := &plc.Node{ID: "k", Name: "KNX", Type: "knx-device", Settings: json.RawMessage(settings), Lists: map[string][]json.RawMessage{}}
	for _, r := range rows {
		n.Lists["objects"] = append(n.Lists["objects"], json.RawMessage(r))
	}
	return n
}

func TestKNXDeviceConfig(t *testing.T) {
	set, cfg, vars, w, err := knxConfig(knxNode(`{}`,
		knxRowJSON(1, "Temp", "REAL", "1/2/3", "9.001", ""),
		knxRowJSON(2, "Light", "BOOL", "1/2/4", "DPT_Switch", `,"write":true,"transmit":false`),
		knxRowJSON(3, "Setpoint", "REAL", "1/2/5", "DPT_Value_Temp", `,"read":false,"update":true`)))
	if err != nil {
		t.Fatal(err)
	}
	if set.Port != 3671 || set.Mode != "tunnelling" || !set.TCP || !set.Discovery || cfg.Address != "1.1.250" ||
		len(cfg.TunnelAddresses) != 1 || cfg.TunnelAddresses[0] != "1.1.251" || cfg.Routing || cfg.Name != "ModBee PLC" {
		t.Fatalf("defaults: %+v %+v", set, cfg)
	}
	p := cfg.Points
	if len(p) != 3 || p[0].Address != "1/2/3:DPT_Value_Temp" || p[0].DataType != "float" || !p[0].Transmit || p[0].Writable || p[0].Read != nil {
		t.Fatalf("row 1: %+v", p)
	}
	if p[1].DataType != "bool" || p[1].Transmit || !p[1].Writable || p[2].Read == nil || *p[2].Read || !p[2].Update {
		t.Fatalf("rows 2, 3: %+v", p)
	}
	if len(vars) != 3 || w["Temp"] || !w["Light"] || !w["Setpoint"] {
		t.Fatalf("vars %+v writable %v", vars, w)
	}
	// The deadband and minimum interval go to the server's row; blank: none.
	_, cfg, _, _, err = knxConfig(knxNode(`{}`, knxRowJSON(1, "Temp", "REAL", "1/2/3", "9.001", `,"deadband":0.5,"minIntervalMs":2000`),
		knxRowJSON(2, "Light", "BOOL", "1/2/4", "1.001", `,"deadband":null,"minIntervalMs":null`)))
	if err != nil || cfg.Points[0].Deadband != 0.5 || cfg.Points[0].MinIntervalMs != 2000 || cfg.Points[1].Deadband != 0 || cfg.Points[1].MinIntervalMs != 0 {
		t.Fatalf("limits: %v %+v", err, cfg.Points)
	}
	_, cfg, _, _, err = knxConfig(knxNode(`{"mode":"routing","multicastGroup":"224.0.23.12"}`))
	if err != nil || !cfg.Routing || cfg.MulticastGroup != "224.0.23.12" {
		t.Fatalf("routing: %v %+v", err, cfg)
	}
	for _, c := range []struct{ settings, row, want string }{
		{`{"mode":"bus"}`, "", "not a mode"},
		{`{}`, knxRowJSON(1, "A", "BOOL", "", "DPT_Switch", ""), "no group address"},
		{`{}`, knxRowJSON(1, "A", "BOOL", "1/2/3", "", ""), "no datapoint type"},
		{`{}`, knxRowJSON(1, "A", "BOOL", "1/2/3", "1.999", ""), "not a KNX datapoint type"},
	} {
		var rows []string
		if c.row != "" {
			rows = append(rows, c.row)
		}
		if _, _, _, _, err := knxConfig(knxNode(c.settings, rows...)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v, want %q", c.settings, c.row, err, c.want)
		}
	}
}

// The role end to end: a tunnelling client reads the program's values, a change is sent, its write goes into the
// program where the row lets it, and a node's new list is taken by the running server.
func TestKNXDeviceRole(t *testing.T) {
	env := &knxEnv{t: t, values: map[int]any{1: 21.5, 2: true}, wrote: map[int]any{}}
	role := &srvRole{env: env, kind: serverKinds["knx-device"], tags: newTags(env)}
	t.Cleanup(role.Close)
	node := knxNode(`{"port":0,"tcp":false,"discovery":false}`,
		knxRowJSON(1, "Temp", "REAL", "1/2/3", "DPT_Value_Temp", ""),
		knxRowJSON(2, "Light", "BOOL", "1/2/4", "1.001", `,"write":true`))
	if err := role.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", role.srv.(*knxServing).Addr().Port())
	dctx, dcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer dcancel()
	c, err := knxclient.DialTunnel(dctx, addr, []tunnel.Option{tunnel.WithConfirm(true, 3*time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	read := func(ga, id string) (any, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		r, err := c.GroupRead(ctx, knx.MustParseGroupAddress(ga), knxclient.WithDPT(id))
		if err != nil {
			return nil, err
		}
		return r.Decode(id)
	}
	write := func(ga, id string, v any) error {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		return c.GroupWrite(ctx, knx.MustParseGroupAddress(ga), v, knxclient.WithDPT(id))
	}
	if v, err := read("1/2/3", "9.001"); err != nil || v != 21.5 {
		t.Fatalf("Temp %v %v", v, err)
	}
	// A change of a transmitting row is sent as a group write.
	sub := c.Subscribe(8, knx.MustParseGroupAddress("1/2/3"))
	role.Changed([]plc.Value{{Var: 1, Value: 19.0}})
	// The server's own writes are paced (knxserver pace.go), so its start-up write of 21.5 may come first.
	deadline := time.After(3 * time.Second)
	for sent := false; !sent; {
		select {
		case tg := <-sub.C():
			v, err := tg.Decode("9.001")
			if err != nil || (v != 19.0 && v != 21.5) {
				t.Fatalf("sent %+v %v", v, err)
			}
			sent = v == 19.0
		case <-deadline:
			t.Fatal("the change was not sent")
		}
	}
	// A writable row's group write goes into the program; a read-only row's is refused.
	if err := write("1/2/4", "1.001", false); err != nil {
		t.Fatal(err)
	}
	if v, ok := env.written(2); !ok || v != false {
		t.Fatalf("Light written %v %v", v, ok)
	}
	if err := write("1/2/3", "9.001", 30.0); err == nil {
		t.Fatal("a read-only row's write was taken")
	}
	if _, ok := env.written(1); ok {
		t.Fatal("a read-only variable was written")
	}
	// A new list, on the same tunnel: Temp is now writable.
	node = knxNode(`{"port":0,"tcp":false,"discovery":false}`,
		knxRowJSON(1, "Temp", "REAL", "1/2/3", "DPT_Value_Temp", `,"write":true`))
	if err := role.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	if err := write("1/2/3", "9.001", 30.0); err != nil {
		t.Fatal(err)
	}
	if v, ok := env.written(1); !ok || v != 30.0 {
		t.Fatalf("Temp written %v %v", v, ok)
	}
	if _, err := read("1/2/4", "1.001"); err == nil {
		t.Fatal("a dropped row still answers")
	}
	st := role.Status().(map[string]any)
	if st["running"] != true || st["writes"] != uint64(2) || st["variables"] != 1 {
		t.Fatalf("status %+v", st)
	}
}

// A row's deadband and minimum interval, through the role: small moves are not sent and a slow drift is, changes
// inside the interval go out once, with the newest value, when it ends; a deadband on on/off is refused.
func TestKNXDeviceDeadbandAndInterval(t *testing.T) {
	env := &knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}} // no value yet: none is sent at the start
	role := &srvRole{env: env, kind: serverKinds["knx-device"], tags: newTags(env)}
	t.Cleanup(role.Close)
	if err := role.Apply(t.Context(), knxNode(`{"port":0,"tcp":false,"discovery":false}`,
		knxRowJSON(1, "Light", "BOOL", "1/2/4", "DPT_Switch", `,"deadband":1`))); err == nil || !strings.Contains(err.Error(), "deadband") {
		t.Fatalf("a deadband on DPT_Switch: %v", err)
	}
	role.Close()
	role = &srvRole{env: env, kind: serverKinds["knx-device"], tags: newTags(env)}
	t.Cleanup(role.Close)
	const iv = 300 * time.Millisecond
	node := knxNode(`{"port":0,"tcp":false,"discovery":false}`,
		knxRowJSON(1, "Temp", "REAL", "1/2/3", "DPT_Value_Temp", `,"deadband":1`),
		knxRowJSON(2, "Level", "REAL", "1/2/5", "DPT_Value_Temp", `,"minIntervalMs":300`))
	if err := role.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", role.srv.(*knxServing).Addr().Port())
	dctx, dcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer dcancel()
	c, err := knxclient.DialTunnel(dctx, addr, []tunnel.Option{tunnel.WithConfirm(true, 3*time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	sub := c.Subscribe(32, knx.MustParseGroupAddress("1/2/3"), knx.MustParseGroupAddress("1/2/5"))
	// The first values are sent at once; then Level's interval after it ends.
	role.Changed([]plc.Value{{Var: 1, Value: 20.0}, {Var: 2, Value: 0.0}})
	for range 2 {
		select {
		case <-sub.C():
		case <-time.After(3 * time.Second):
			t.Fatal("the first values were not sent")
		}
	}
	time.Sleep(iv + 50*time.Millisecond)
	for _, v := range []float64{20.4, 20.8, 21.2, 21.6, 22.0} {
		role.Changed([]plc.Value{{Var: 1, Value: v}})
		time.Sleep(30 * time.Millisecond)
	}
	for _, v := range []float64{1, 2, 3} {
		role.Changed([]plc.Value{{Var: 2, Value: v}})
		time.Sleep(20 * time.Millisecond)
	}
	got := map[string][]any{}
	for done := false; !done; {
		select {
		case tg := <-sub.C():
			v, _ := tg.Decode("9.001")
			got[tg.Group.String()] = append(got[tg.Group.String()], v)
		case <-time.After(iv + 300*time.Millisecond):
			done = true
		}
	}
	if fmt.Sprint(got["1/2/3"]) != "[21.2]" || fmt.Sprint(got["1/2/5"]) != "[1 3]" {
		t.Fatalf("sent %v, want 1/2/3 [21.2] (the drift past 1 from 20) and 1/2/5 [1 3] (the first, then the newest)", got)
	}
}
