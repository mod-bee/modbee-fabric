// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"context"
	"fmt"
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

// coreLink is the server's side of core's internal API (/api/v1/iec104-server/internal):
//   - the config (settings and point map), fetched again when its version (asked every second) changed;
//   - a controlling station's command, through core's one write path (checked, read back, audited as "IEC 104 client
//     <address>");
//   - its status (sessions, event queues, requests, last clock synchronisation, last error) every 5 s;
//
// and the tags' live values over core's /api/v1/live (core silent for 3 s: every point is reported not topical).
type coreLink struct{ c *northbound.Core }

// Write is core's write path for a controlling station's command.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (WriteResult, error) {
	var out WriteResult
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out)
	return out, err
}

func (l coreLink) config(ctx context.Context) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
	return cfg, err
}

// Run is the IEC 104 server as the agent runs it (modbee-drivers --server iec104): the config first (nothing is served
// before it), then it listens on port until ctx ends. It returns an error only when it cannot listen.
func Run(ctx context.Context, c *northbound.Core, version string, port int, pki string, logf func(string, ...any)) error {
	link := coreLink{c}
	s := New(link, pki, logf)
	report := func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
	}
	for {
		cfg, err := link.config(ctx)
		if err == nil {
			if err = s.SetConfig(cfg); err == nil {
				break
			}
		}
		logf("waiting for gateway-core's config: %v", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	if _, err := s.Start(fmt.Sprintf(":%d", port)); err != nil {
		s.Fail("cannot listen on port %d: %v", port, err)
		report()
		return err
	}
	logf("ModBee IEC 104 server %s listening on port %d", version, port)
	go follow(ctx, c, s, logf)
	go watchConfig(ctx, link, s, logf)
	go func() {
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
	}()
	<-ctx.Done()
	s.Stop()
	return nil
}

// follow keeps the points' values live from core's live values; their loss for staleAfter makes them not topical.
func follow(ctx context.Context, c *northbound.Core, s *Server, logf func(string, ...any)) {
	var lost *time.Timer // the Live callbacks run on one goroutine
	c.Live(ctx, s.SetValues, func(up bool) {
		if up {
			if lost != nil {
				lost.Stop()
				lost = nil
			}
			return
		}
		if lost == nil {
			logf("the live values from gateway-core stopped; reconnecting")
			lost = time.AfterFunc(staleAfter, func() {
				s.SetStale()
				s.Fail("gateway-core's live values stopped: every point is reported not topical")
			})
		}
	})
}

// watchConfig takes a new config when its version changes.
func watchConfig(ctx context.Context, link coreLink, s *Server, logf func(string, ...any)) {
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
		err := link.c.Call(rctx, http.MethodGet, "/version", nil, &v)
		cancel()
		if err != nil || v.Version == s.Version() {
			continue
		}
		cfg, err := link.config(ctx)
		if err == nil {
			err = s.SetConfig(cfg)
		}
		if err != nil {
			s.Fail("the new config was not taken: %v", err)
		} else {
			logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		}
	}
}
