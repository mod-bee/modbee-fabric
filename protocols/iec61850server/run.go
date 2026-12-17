// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery  = time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the server's side of core's internal API (/api/v1/iec61850-server/internal): the config, fetched again
// when its version changes; a client's write or control through core's one write path (checked, read back, audited
// as the IEC 61850 client at its address); the gateway's history for the logs; its status every 5 s, for the
// Settings card. The values come from core's live values (/api/v1/live).
type coreLink struct{ c *northbound.Core }

func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (northbound.Value, error) {
	var out struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Value   any    `json:"value"`
		Quality int    `json:"quality"`
	}
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return northbound.Value{}, err
	}
	if !out.OK {
		return northbound.Value{}, errors.New(out.Error)
	}
	if out.Value == nil {
		return northbound.Value{}, nil
	}
	return northbound.Value{ID: tagID, V: out.Value, Q: out.Quality, T: time.Now().UnixMilli()}, nil
}

func (l coreLink) History(ctx context.Context, tagIDs []string, from time.Time, limit int) ([]Sample, error) {
	q := url.Values{"tagIds": {strings.Join(tagIDs, ",")}, "from": {strconv.FormatInt(from.UnixMilli(), 10)}, "limit": {strconv.Itoa(limit)}}
	var out struct {
		Rows []Sample `json:"rows"`
	}
	err := l.c.Call(ctx, http.MethodGet, "/history?"+q.Encode(), nil, &out)
	return out.Rows, err
}

func (l coreLink) config(ctx context.Context) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
	return cfg, err
}

func (l coreLink) version(ctx context.Context) (int, error) {
	var v struct {
		Version int `json:"version"`
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/version", nil, &v)
	return v.Version, err
}

// Run is the IEC 61850 server as the agent runs it (modbee-drivers --server iec61850): the config (nothing answers
// before it), then the IED until ctx ends. dir is its own folder (the CID file, the setting groups' values).
func Run(ctx context.Context, c *northbound.Core, version string, port int, dir string, logf func(string, ...any)) error {
	link := coreLink{c}
	s := New(link, dir, port, version, logf)
	defer s.Close()
	report := func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
	}
	for {
		cfg, err := link.config(ctx)
		if err == nil {
			if err = s.SetConfig(ctx, cfg); err == nil {
				break
			}
		}
		logf("waiting for gateway-core's config: %v", err)
		s.Fail("the config was not taken: %v", err)
		report()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	logf("ModBee IEC 61850 server %s answering on port %d as %s", version, port, s.Status().IED)
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, logf)
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	report()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			report()
		}
	}
}

// follow takes a new config when its version changes.
func follow(ctx context.Context, link coreLink, s *Server, logf func(string, ...any)) {
	t := time.NewTicker(versionEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		v, err := link.version(ctx)
		if err != nil || v == s.Version() {
			continue
		}
		cfg, err := link.config(ctx)
		if err == nil {
			err = s.SetConfig(ctx, cfg)
		}
		if err != nil {
			s.Fail("the new config was not taken: %v", err)
		} else {
			logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		}
	}
}
