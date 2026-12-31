// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	versionEvery  = time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// coreLink is the server's side of core's internal API (/api/v1/modbus-server/internal):
//   - the config (unit ids, allowlist, register map, identity), fetched again when its version changes;
//   - a client's write, through core's one write path (checked, read back, audited as "Modbus client <address>");
//   - its status (clients, requests per minute, last error) every 5 s, for the Settings card;
//   - the commands a person gives on the card (end a client's connection).
//
// The values come from core's live values (/api/v1/live): while that stream is down nothing is answered as live.
type coreLink struct{ c *northbound.Core }

// Write is core's write path for a client's write: the exception to answer when it is refused.
func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) (*Value, byte, error) {
	var out struct {
		OK        bool   `json:"ok"`
		Exception int    `json:"exception"`
		Error     string `json:"error"`
		Value     any    `json:"value"`
		Quality   int    `json:"quality"`
	}
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := l.c.Call(ctx, http.MethodPost, "/write", map[string]any{"tagId": tagID, "value": v, "client": client}, &out); err != nil {
		return nil, ExDeviceFailure, err
	}
	if out.OK {
		if out.Quality == 0 {
			return nil, 0, nil
		}
		return &Value{V: out.Value, Q: out.Quality}, 0, nil
	}
	ex := byte(out.Exception)
	if ex == 0 {
		ex = ExDeviceFailure
	}
	return nil, ex, errors.New(out.Error)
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

// Run is the Modbus server as the agent runs it (modbee-drivers --server modbus): the map first (nothing is answered
// before it), then it listens on port, within lim, until ctx ends. It returns an error only when it cannot listen.
func Run(ctx context.Context, c *northbound.Core, version string, port int, lim Limits, logf func(string, ...any)) error {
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
	s.SetStale() // until the live values come
	if _, err := s.Start(fmt.Sprintf(":%d", port), lim); err != nil {
		s.Fail("cannot listen on port %d: %v", port, err)
		report()
		return err
	}
	if lim.Line != nil {
		go func() {
			if err := s.ServeLine(ctx, *lim.Line); err != nil {
				s.Fail("the serial line: %v", err)
			}
		}()
	}
	switch {
	case lim.Security.TLS && (lim.UDP || lim.Tunnel != nil):
		s.Fail("clients connect over TLS only: UDP and serial frames over the network are not answered")
	default:
		if lim.UDP {
			if _, err := s.StartUDP(fmt.Sprintf(":%d", port)); err != nil {
				s.Fail("cannot listen on UDP port %d: %v", port, err)
			} else {
				logf("ModBee Modbus server %s listening on UDP port %d", version, port)
			}
		}
		if t := lim.Tunnel; t != nil {
			if _, err := s.StartTunnel("", *t); err != nil {
				s.Fail("cannot listen on port %d for serial frames over the network: %v", t.Port, err)
			} else {
				logf("ModBee Modbus server %s listening on port %d for serial frames (%s)", version, t.Port, t.Kind)
			}
		}
	}
	if lim.Security.TLS {
		logf("ModBee Modbus server %s listening on port %d (Modbus/TCP Security: TLS, client certificates of the client CA, read-write roles %v, read-only roles %v)", version, port, lim.Security.ReadWrite, lim.Security.ReadOnly)
	} else {
		logf("ModBee Modbus server %s listening on port %d", version, port)
	}
	go c.Live(ctx, s.TakeValues, func(up bool) {
		if !up {
			s.SetStale()
			s.Fail("the live values from gateway-core stopped; reconnecting")
		}
	})
	go follow(ctx, link, s, logf)
	go c.Commands(ctx, s.Command)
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
