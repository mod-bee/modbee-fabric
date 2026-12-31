// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type busConfig struct {
	Version int `json:"version"`
}

// role is a role on a bus that takes its time: it counts what is done to it at once.
type role struct {
	version, at, most atomic.Int32
	on                atomic.Bool
}

func (r *role) one(do func()) {
	n := r.at.Add(1)
	defer r.at.Add(-1)
	r.most.Store(max(r.most.Load(), n))
	time.Sleep(150 * time.Millisecond)
	do()
}

func (r *role) SetConfig(c busConfig) error {
	r.one(func() { r.version.Store(int32(c.Version)) })
	return nil
}
func (r *role) Version() int      { return int(r.version.Load()) }
func (r *role) SetValues([]Value) {}
func (r *role) SetStale()         {}
func (r *role) Start() error      { r.one(func() { r.on.Store(true) }); return nil }
func (r *role) Up() bool          { r.one(func() { r.on.Store(false) }); return false }
func (r *role) Stop()             { r.one(func() { r.on.Store(false) }) }
func (r *role) Fail(string, ...any) {
}

func TestABusIsOpenedAndClosedByOneAtATime(t *testing.T) {
	var version atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		n := version.Load()
		if strings.HasSuffix(q.URL.Path, "/version") {
			n = version.Add(1) // a new config each time it asks
		}
		_ = json.NewEncoder(w).Encode(busConfig{Version: int(n)})
	}))
	defer hs.Close()
	ctx, stop := context.WithCancel(t.Context())
	r, done := &role{}, make(chan struct{})
	go func() {
		defer close(done)
		RunBus[busConfig](ctx, &Core{URL: hs.URL, Name: "x", HTTP: hs.Client()}, r, func(busConfig) int { return 0 }, func() any { return nil }, t.Logf)
	}()
	time.Sleep(5 * time.Second)
	stop()
	<-done
	if n := r.most.Load(); n != 1 {
		t.Errorf("%d at once", n)
	}
	if r.Version() < 2 {
		t.Error("no config was taken again")
	}
	time.Sleep(300 * time.Millisecond)
	if r.on.Load() {
		t.Error("it is on the bus after it was stopped")
	}
}
