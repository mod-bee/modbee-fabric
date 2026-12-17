// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/otfabric/go-ethernetip/cip"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery  = time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the server's side of core's internal API (/api/v1/ethernetip-server/internal):
//   - the config (allowlist, identity, limits, transport, assemblies, Logix tags), fetched again when its version
//     changes;
//   - a client's write, through core's one write path (checked, read back, audited as "EtherNet/IP client <who>");
//   - its status (sessions, connections, requests per minute, last error) every 5 s, for the Settings card;
//   - the commands a person gives on the card (end a client's connection, close a CIP connection).
//
// The values come from core's live values (/api/v1/live).
type coreLink struct{ c *northbound.Core }

// Write is core's write path for a client's write: the general status to answer when it is refused.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (*northbound.Value, cip.GeneralStatus, error) {
	var out struct {
		OK      bool   `json:"ok"`
		Status  int    `json:"status"`
		Error   string `json:"error"`
		Value   any    `json:"value"`
		Quality int    `json:"quality"`
	}
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return nil, StatusDeviceState, err
	}
	if out.OK {
		if out.Quality == 0 {
			return nil, StatusOK, nil
		}
		return &northbound.Value{ID: tagID, V: out.Value, Q: out.Quality}, StatusOK, nil
	}
	st := cip.GeneralStatus(out.Status)
	if st == StatusOK {
		st = StatusDeviceState
	}
	return nil, st, errors.New(out.Error)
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

// Run is the EtherNet/IP server as the agent runs it (modbee-drivers --server ethernetip): the config first (nothing
// is served before it), then it listens on port (TCP sessions, UDP ListIdentity) and ioPort (UDP I/O) until ctx
// ends. pki is the folder of its TLS certificates. It returns an error only when it cannot listen.
func Run(ctx context.Context, c *northbound.Core, version string, port, ioPort int, pki string, logf func(string, ...any)) error {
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
	if err := s.Start(ctx, port, ioPort); err != nil {
		s.Fail("cannot listen on port %d (I/O %d): %v", port, ioPort, err)
		report()
		return err
	}
	logf("ModBee EtherNet/IP server %s listening on port %d, I/O on UDP %d", version, port, ioPort)
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, logf)
	go c.Commands(ctx, s.Command)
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
			transport := "TCP"
			if cfg.Security == "tls" {
				transport = "TLS"
			}
			logf("config %d taken (%d assemblies, %d Logix tags, %s)", cfg.Version, len(cfg.Assemblies), len(cfg.Tags), transport)
		}
	}
}
