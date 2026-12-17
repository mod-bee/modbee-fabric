// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"net/http"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	valuesEvery   = 250 * time.Millisecond
	staleAfter    = 3 * time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
)

// Run is the BACnet server as the agent runs it (modbee-drivers --server bacnet), on core's internal API: the config
// first (nothing is served before it) and again when the values say its version changed; the served tags' values every
// 250 ms (core silent for 3 s: every object a communication failure); a client's write through core's one write path;
// the recipient list a client changed; its status every 5 s. It returns an error only when it cannot open its port.
func Run(ctx context.Context, c *northbound.Core, version string, port int, iface string, logf func(string, ...any)) error {
	s := New(c, port, iface, version, logf)
	report := func() {
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Call(rctx, http.MethodPost, "/status", s.Status(rctx), nil)
	}
	for {
		cfg, err := configAndValues(ctx, c, s)
		if err == nil {
			if err = s.Apply(cfg); err == nil {
				break
			}
		}
		if isListen(err) {
			s.Fail("%v", err)
			report()
			return err
		}
		logf("waiting for gateway-core's config: %v", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	logf("ModBee BACnet server %s: device %d %s", version, s.instance(), s.where(port))
	go pollValues(ctx, c, s, logf)
	go keepRecipients(ctx, c, s)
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
	s.Close()
	return nil
}

// listenError is a port that does not open: the process ends (the agent restarts it, and the card shows why).
type listenError struct{ error }

func isListen(err error) bool {
	_, ok := err.(listenError)
	return ok
}

func config(ctx context.Context, c *northbound.Core) (Config, error) {
	var cfg Config
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := c.Call(ctx, http.MethodGet, "/config", nil, &cfg)
	return cfg, err
}

// configAndValues is the config, and the values of its tags taken first: an object starts with its tag's value (an
// object made before it has one is a communication failure, which an object that reports intrinsically would send as
// a fault).
func configAndValues(ctx context.Context, c *northbound.Core, s *Server) (Config, error) {
	cfg, err := config(ctx, c)
	if err != nil {
		return cfg, err
	}
	var r valuesReply
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if c.Call(rctx, http.MethodGet, "/values", nil, &r) == nil && r.Version == cfg.Version {
		s.SetValues(r.Values)
	}
	return cfg, nil
}

type valuesReply struct {
	Version int                `json:"version"`
	Values  []northbound.Value `json:"values"`
}

// pollValues keeps the objects' values live and the config current.
func pollValues(ctx context.Context, c *northbound.Core, s *Server, logf func(string, ...any)) {
	t := time.NewTicker(valuesEvery)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var r valuesReply
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.Call(rctx, http.MethodGet, "/values", nil, &r)
		cancel()
		if err != nil {
			if time.Since(last) > staleAfter {
				s.SetStale()
				s.Fail("gateway-core is not answering: %v", err)
			}
			continue
		}
		last = time.Now()
		if r.Version != s.Version() {
			cfg, err := configAndValues(ctx, c, s)
			if err == nil {
				err = s.Apply(cfg)
			}
			if err != nil {
				s.Fail("the new config was not taken: %v", err)
			} else {
				logf("config %d taken (%d objects)", cfg.Version, len(cfg.Points))
			}
		}
		s.SetValues(r.Values)
	}
}

// keepRecipients hands core the Notification Class's Recipient_List when a client changed it.
func keepRecipients(ctx context.Context, c *northbound.Core, s *Server) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.recipients:
		}
		list, by, changed := s.recipientsNow(ctx)
		if !changed {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, requestBudget)
		if err := c.Call(rctx, http.MethodPost, "/recipients", map[string]any{"recipients": list, "client": by}, nil); err != nil {
			s.Fail("the recipient list %s set was not kept: %v", by, err)
		}
		cancel()
	}
}
