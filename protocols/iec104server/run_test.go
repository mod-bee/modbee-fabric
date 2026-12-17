// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/otfabric/go-iec60870-5/asdu"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// liveCore is gateway-core's side of the process: the internal API (config, version, write, status) and the live
// values, for its service token only.
type liveCore struct {
	mu      sync.Mutex
	cfg     Config
	writes  []map[string]any
	reports []Status
	live    chan []northbound.Value
}

func (f *liveCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(northbound.Header) != "secret" {
		http.Error(w, `{"message":"Not this gateway's IEC 104 server."}`, http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/api/v1/live" {
		f.serveLive(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch strings.TrimPrefix(r.URL.Path, "/api/v1/iec104-server/internal") {
	case "/config":
		reply(f.cfg)
	case "/version":
		reply(map[string]int{"version": f.cfg.Version})
	case "/write":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.writes = append(f.writes, in)
		reply(map[string]any{"ok": true, "value": in["value"], "quality": 192})
	case "/status":
		var st Status
		_ = json.NewDecoder(r.Body).Decode(&st)
		f.reports = append(f.reports, st)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *liveCore) serveLive(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx := r.Context()
	if _, msg, err := ws.Read(ctx); err != nil || !strings.Contains(string(msg), `"ids":"*"`) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case vals := <-f.live:
			b, _ := json.Marshal(map[string]any{"type": "values", "values": vals})
			if ws.Write(ctx, websocket.MessageText, b) != nil {
				return
			}
		}
	}
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// The process as the agent runs it: the config from core, the values from core's live socket (the first message the
// baseline, each change after it spontaneous), a command through core's write path named for the station, its status
// every five seconds, and a new config taken when its version changes.
func TestRunAgainstCore(t *testing.T) {
	core := &liveCore{cfg: Config{Version: 1, Points: testMap[:4]}, live: make(chan []northbound.Value, 8)}
	hs := httptest.NewServer(core)
	defer hs.Close()
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, &northbound.Core{URL: hs.URL, Token: "secret", Name: "iec104-server", HTTP: hs.Client()}, "test", port, t.TempDir(), t.Logf)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	core.live <- []northbound.Value{val("run", true, 192), val("breaker", false, 192), val("tap", 2.0, 192), val("flow", 1.5, 192)}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not listening")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cl, col := dial(t, addr)
	bg := context.Background()
	var flow float32
	for time.Now().Before(deadline) { // the baseline arrives through the live socket
		all, err := cl.Interrogate(bg, 1, asdu.QOIStation)
		if err != nil {
			t.Fatal(err)
		}
		if mf, ok := objects(all)[4001].(asdu.MeasuredFloat); ok && mf.Quality == 0 {
			flow = mf.Value
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if flow != 1.5 {
		t.Fatalf("the live value by interrogation: %v", flow)
	}
	core.live <- []northbound.Value{val("flow", 9.0, 192)}
	sp := col.wait(t, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseSpontaneous && a.Type == asdu.M_ME_NC_1 })
	if sp.First().(asdu.MeasuredFloat).Value != 9 {
		t.Fatalf("spontaneous: %v", sp)
	}
	if err := cl.Command(bg, 1, asdu.SetpointFloat{IOA: 5001, Value: 4.25}); err != nil {
		t.Fatal(err)
	}
	core.mu.Lock()
	w := core.writes
	core.mu.Unlock()
	if len(w) != 1 || w[0]["tagId"] != "flow" || w[0]["value"] != 4.25 || w[0]["client"] != "127.0.0.1" {
		t.Fatalf("writes: %v", w)
	}
	// A new map: the version changes, the process takes it within a second or two.
	core.mu.Lock()
	core.cfg = Config{Version: 2, Points: append(append([]Point(nil), testMap[:4]...), testMap[4])}
	core.mu.Unlock()
	core.live <- []northbound.Value{val("level", 77.0, 192)}
	for {
		r, err := cl.Read(bg, 1, 4002)
		if err == nil && r.First().(asdu.MeasuredScaled).Value == 77 {
			break
		}
		if time.Now().After(deadline.Add(5 * time.Second)) {
			t.Fatalf("the new point: %v %v", r, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	core.mu.Lock()
	reports := append([]Status(nil), core.reports...)
	core.mu.Unlock()
	if len(reports) == 0 || reports[0].Queues[0].Group != "default" {
		t.Fatalf("status reports: %+v", reports)
	}
}
