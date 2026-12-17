// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopenserver

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery = time.Second
	statusEvery  = 5 * time.Second
	busEvery     = time.Second
	configBudget = 10 * time.Second
)

// coreLink is the node's side of core's internal API (/api/v1/canopen-server/internal):
//   - the config (the bus, the node, its PDOs, the map), fetched again when its version changes;
//   - a master's write, through core's one write path (checked, read back, audited as "CANopen master, node <id>");
//   - its EDS, each time its dictionary is made, for the Settings card to hand out;
//   - its status (node-ID, NMT state, the bus, emergencies, requests, last error) every 5 s.
//
// The values come from core's live values (/api/v1/live).
type coreLink struct{ c *northbound.Core }

func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (bool, error) {
	var out struct {
		OK       bool   `json:"ok"`
		Hardware bool   `json:"hardware"`
		Error    string `json:"error"`
	}
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return true, err
	}
	if !out.OK {
		return out.Hardware, errors.New(out.Error)
	}
	return false, nil
}

func (l coreLink) config(ctx context.Context) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, configBudget)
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

// Run is the CANopen node as the agent runs it (modbee-drivers --server canopen): the config first (nothing is on the
// bus before it), then the node until ctx ends. A bus that is not there, or goes away, is opened again every second;
// the node keeps an LSS node-ID in its working folder.
func Run(ctx context.Context, c *northbound.Core, version string, logf func(string, ...any)) error {
	link := coreLink{c}
	// The node's folder: the agent runs it in its own (the store's default is there); the EDS is written beside it.
	storeFile := northbound.Env("MODBEE_CANOPEN_STORE", "canopen-node.store", "CANopen node")
	s := New(link, storeFile, logf)
	s.OnEDS(func(b []byte) {
		if err := os.WriteFile(filepath.Join(filepath.Dir(storeFile), "modbee-gateway.eds"), b, 0o644); err != nil {
			s.Fail("the EDS file: %v", err)
		}
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Call(rctx, http.MethodPost, "/eds", map[string]string{"eds": string(b)}, nil)
	})
	report := func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
	}
	for {
		cfg, err := link.config(ctx)
		if err == nil {
			cfg.SoftwareVersion = version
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
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, version, logf)
	logf("ModBee CANopen node %s starting", version)
	bus := time.NewTicker(busEvery)
	defer bus.Stop()
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	up := false
	for {
		if !up {
			if err := s.Start(); err != nil {
				s.Fail("the bus: %v", err)
			} else {
				up = true
				logf("on the bus")
			}
		} else if !s.Up() {
			up = false
			s.Fail("the bus went away; opening it again")
		}
		select {
		case <-ctx.Done():
			s.Stop()
			return nil
		case <-t.C:
			report()
		case <-bus.C:
		}
	}
}

// follow takes a new config when its version changes.
func follow(ctx context.Context, link coreLink, s *Server, version string, logf func(string, ...any)) {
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
			cfg.SoftwareVersion = version
			err = s.SetConfig(cfg)
		}
		if err != nil {
			s.Fail("the new config was not taken: %v", err)
		} else {
			logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		}
	}
}
