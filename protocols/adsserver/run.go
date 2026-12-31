// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/otfabric/go-ads/adscodec"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery  = time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the server's side of core's internal API (/api/v1/ads-server/internal):
//   - the config (its AMS Net ID and port, the clients it lets in, the map), fetched again when its version changes;
//   - a client's write, through core's one write path (checked, read back, audited as "ADS client <address>, AMS <Net ID>");
//   - its status (clients, who was turned away, requests per minute, last error) every 5 s, for the Settings card;
//   - the command a person gives on the card (end a client's connection).
//
// The values come from core's live values (/api/v1/live).
type coreLink struct{ c *northbound.Core }

// Write is core's write path for a client's write: the code to answer when it is refused.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (*northbound.Value, adscodec.ReturnCode, error) {
	var out struct {
		OK      bool   `json:"ok"`
		Code    uint32 `json:"code"`
		Error   string `json:"error"`
		Value   any    `json:"value"`
		Quality int    `json:"quality"`
	}
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return nil, adscodec.CodeDeviceError, err
	}
	if out.OK {
		if out.Quality == 0 {
			return nil, adscodec.CodeOK, nil
		}
		return &northbound.Value{ID: tagID, V: out.Value, Q: out.Quality}, adscodec.CodeOK, nil
	}
	code := adscodec.ReturnCode(out.Code)
	if code == 0 || code == adscodec.CodeOK {
		code = adscodec.CodeDeviceError
	}
	return nil, code, errors.New(out.Error)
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

// Run is the ADS server as the agent runs it (modbee-drivers --server ads): the map first (nothing is served before
// it), then it listens on port until ctx ends. It returns an error only when it cannot listen.
func Run(ctx context.Context, c *northbound.Core, version string, port int, logf func(string, ...any)) error {
	link := coreLink{c}
	s := New(link, logf)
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
	if _, err := s.Start(ctx, fmt.Sprintf(":%d", port)); err != nil {
		s.Fail("cannot listen on port %d: %v", port, err)
		report()
		return err
	}
	logf("ModBee ADS server %s listening on port %d", version, port)
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, logf)
	go c.Commands(ctx, s.command)
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	report()
	for {
		select {
		case <-ctx.Done():
			s.Stop()
			return nil
		case <-t.C:
			report()
		}
	}
}

// command carries out what a person asked for on the card: disconnect {id}, a client by its id in the status.
func (s *Server) command(_ context.Context, cmd northbound.Command) (any, error) {
	if cmd.Kind != "disconnect" {
		return nil, northbound.ErrUnknownCommand
	}
	var a struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(cmd.Args, &a); err != nil {
		return nil, err
	}
	return nil, s.Disconnect(a.ID.String())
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
			err = s.SetConfig(cfg)
		}
		if err != nil {
			s.Fail("the new config was not taken: %v", err)
		} else {
			logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		}
	}
}
