// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadrserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	statusEvery   = 5 * time.Second
	configEvery   = 2 * time.Second
	requestBudget = 10 * time.Second
)

type coreLink struct{ c *northbound.Core }

func (l coreLink) Config(ctx context.Context) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := l.c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
	return cfg, err
}

func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) error {
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return err
	}
	if !out.OK {
		return errors.New(out.Error)
	}
	return nil
}

// restartNeeded: what Start fixed changed (the clients, notifications, the address or the certificate).
func restartNeeded(a, b Config) bool {
	return a.PublicURL != b.PublicURL || a.Webhooks != b.Webhooks || a.InsecureWebhooks != b.InsecureWebhooks || a.WebSocket != b.WebSocket ||
		a.CertPem != b.CertPem || a.KeyPem != b.KeyPem || !slices.EqualFunc(a.Clients, b.Clients, func(x, y Client) bool {
		return x.ID == y.ID && x.Secret == y.Secret && x.Role == y.Role
	})
}

// Run serves the VTN on port until ctx ends, with core's config and tag values; storePath keeps its objects (VENs,
// reports, subscriptions) across restarts.
func Run(ctx context.Context, c *northbound.Core, version string, port int, storePath string, logf func(string, ...any)) error {
	link := coreLink{c}
	var cfg Config
	for {
		var err error
		if cfg, err = link.Config(ctx); err == nil {
			break
		}
		logf("waiting for gateway-core's config: %v", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(configEvery):
		}
	}
	start := func(cfg Config) (*Server, error) {
		s := New(link, slog.Default())
		if err := s.Start(fmt.Sprintf(":%d", port), cfg, storePath); err != nil {
			return nil, err
		}
		lctx, lcancel := context.WithCancel(ctx)
		s.onStop = lcancel
		go c.Live(lctx, s.SetValues, func(up bool) {
			if !up {
				s.Fail("gateway-core is not answering")
			}
		})
		return s, nil
	}
	s, err := start(cfg)
	if err != nil {
		logf("cannot serve on port %d: %v", port, err)
		_ = c.Call(context.Background(), http.MethodPost, "/status", map[string]any{"lastError": map[string]any{"at": time.Now(), "message": err.Error()}}, nil)
		return err
	}
	logf("ModBee OpenADR VTN %s listening on port %d", version, port)
	report := func() {
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
	}
	status := time.NewTicker(statusEvery)
	defer status.Stop()
	poll := time.NewTicker(configEvery)
	defer poll.Stop()
	report()
	for {
		select {
		case <-ctx.Done():
			s.Stop()
			return nil
		case <-status.C:
			report()
		case <-poll.C:
			next, err := link.Config(ctx)
			if err != nil || next.Version == cfg.Version {
				continue
			}
			if restartNeeded(cfg, next) {
				s.Stop()
				if s, err = start(next); err != nil {
					logf("cannot serve on port %d: %v", port, err)
					return err
				}
			} else {
				s.SetConfig(next)
			}
			logf("config %d taken (%d programs, %d clients)", next.Version, len(next.Programs), len(next.Clients))
			cfg = next
		}
	}
}
