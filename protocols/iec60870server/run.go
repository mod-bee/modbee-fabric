// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870server

import (
	"context"
	"net/http"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery  = time.Second
	staleAfter    = 3 * time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// CoreLink is a server's side of core's internal API (/api/v1/<name>-server/internal): the config (settings and map),
// fetched again when its version (asked every second) changed; a controlling station's command through core's one
// write path (checked, read back, audited with the client's name); the server's status every five seconds; and the
// tags' live values over core's /api/v1/live.
type CoreLink struct{ C *northbound.Core }

// Write is core's write path for a controlling station's command.
func (l CoreLink) Write(ctx context.Context, tagID string, v any, client string) (WriteResult, error) {
	var out WriteResult
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.C.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out)
	return out, err
}

// Config reads the config into out.
func (l CoreLink) Config(ctx context.Context, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	return l.C.Call(ctx, http.MethodGet, "/config", nil, out)
}

// FirstConfig reads the config until apply takes it (nothing is served before it); false when ctx ended first.
func (l CoreLink) FirstConfig(ctx context.Context, apply func(ctx context.Context) error, logf func(string, ...any)) bool {
	for {
		err := apply(ctx)
		if err == nil {
			return true
		}
		logf("waiting for gateway-core's config: %v", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
}

// Report sends status() to core every five seconds until ctx ends (and once at once).
func (l CoreLink) Report(ctx context.Context, status func() any) {
	report := func() {
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = l.C.Call(rctx, http.MethodPost, "/status", status(), nil)
	}
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	report()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			report()
		}
	}
}

// Follow keeps values live from core's live values; their loss for three seconds calls stale.
func (l CoreLink) Follow(ctx context.Context, values func([]northbound.Value), stale func(), logf func(string, ...any)) {
	var lost *time.Timer // the Live callbacks run on one goroutine
	l.C.Live(ctx, values, func(up bool) {
		if up {
			if lost != nil {
				lost.Stop()
				lost = nil
			}
			return
		}
		if lost == nil {
			logf("the live values from gateway-core stopped; reconnecting")
			lost = time.AfterFunc(staleAfter, stale)
		}
	})
}

// Watch takes a new config (apply) when its version differs from the one served (version).
func (l CoreLink) Watch(ctx context.Context, version func() int, apply func(ctx context.Context) error, fail func(string, ...any)) {
	t := time.NewTicker(versionEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var v struct {
			Version int `json:"version"`
		}
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := l.C.Call(rctx, http.MethodGet, "/version", nil, &v)
		cancel()
		if err != nil || v.Version == version() {
			continue
		}
		if err := apply(ctx); err != nil {
			fail("the new config was not taken: %v", err)
		}
	}
}
