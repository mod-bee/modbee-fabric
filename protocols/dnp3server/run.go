// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-dnp3/app"
)

const (
	configEvery   = 2 * time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the outstation's side of core's internal API (/api/v1/dnp3-server/internal):
//   - the config (settings, keys, point map), fetched again every two seconds and taken when its version changed;
//   - a master's command or write, through core's one write path (checked, read back, audited as "DNP3 master …");
//   - its status (masters, requests per minute, commands, last error) every 5 s, for the Settings card.
//
// The values come on core's /api/v1/live.
type coreLink struct{ c *northbound.Core }

// Write is core's write path for a master's command: the status to answer when it is refused.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (*northbound.Value, app.CommandStatus, error) {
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
		return nil, app.StatusHardwareError, err
	}
	if out.OK {
		if out.Quality == 0 {
			return nil, 0, nil
		}
		return &northbound.Value{ID: tagID, V: out.Value, Q: out.Quality, T: time.Now().UnixMilli()}, 0, nil
	}
	st := app.CommandStatus(out.Status)
	if st == 0 {
		st = app.StatusHardwareError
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

// Run is the outstation as the agent runs it (modbee-drivers --server dnp3): the config first (nothing is served
// before it), then it serves until ctx ends. It returns an error only when it cannot listen on its port.
func Run(ctx context.Context, c *northbound.Core, version string, port int, logf func(string, ...any)) error {
	link := coreLink{c}
	s := New(link, port, logf)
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
			if errors.Is(err, ErrListen) {
				s.Fail("%v", err)
				report()
				return err
			}
			s.Fail("the config is not served: %v", err)
			report()
		} else {
			logf("waiting for gateway-core's config: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(configEvery):
		}
	}
	logf("ModBee DNP3 outstation %s: %s", version, s.describe())
	go c.Live(ctx, s.SetValues, func(up bool) {
		if !up {
			logf("the live values from gateway-core stopped; reconnecting")
		}
		s.LinkUp(up)
	})
	cfgTick := time.NewTicker(configEvery)
	statusTick := time.NewTicker(statusEvery)
	defer cfgTick.Stop()
	defer statusTick.Stop()
	report()
	for {
		select {
		case <-ctx.Done():
			s.Close()
			return nil
		case <-statusTick.C:
			report()
		case <-cfgTick.C:
			cfg, err := link.config(ctx)
			if err != nil || cfg.Version == s.Version() {
				continue
			}
			if err := s.SetConfig(cfg); err != nil {
				s.Fail("the new config was not taken: %v", err)
				continue
			}
			logf("config %d taken: %s", cfg.Version, s.describe())
		}
	}
}
