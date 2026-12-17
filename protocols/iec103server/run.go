// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103server

import (
	"context"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// Run is the IEC 103 server as the agent runs it (modbee-drivers --server iec103): the config first (nothing is served
// before it), then its line until ctx ends; port is the TCP port of a line the gateway listens on. It returns an error
// only when it cannot listen.
func Run(ctx context.Context, c *northbound.Core, version string, port int, logf func(string, ...any)) error {
	link := iec60870server.CoreLink{C: c}
	s := New(link, logf)
	apply := func(ctx context.Context) error {
		var cfg Config
		if err := link.Config(ctx, &cfg); err != nil {
			return err
		}
		if err := s.SetConfig(cfg); err != nil {
			return err
		}
		logf("config %d taken (%d points)", cfg.Version, len(cfg.Points))
		return nil
	}
	if !link.FirstConfig(ctx, apply, logf) {
		return nil
	}
	go link.Follow(ctx, s.SetValues, func() {
		s.SetStale()
		s.Fail("gateway-core's live values stopped: every measurand is sent with its error flag")
	}, logf)
	go link.Watch(ctx, s.Version, apply, s.Fail)
	go link.Report(ctx, func() any { return s.Status() })
	logf("ModBee IEC 103 server %s serving its line (%s)", version, s.Status().Line)
	if err := s.Serve(ctx, port); err != nil {
		s.Fail("cannot listen on port %d: %v", port, err)
		return err
	}
	return nil
}
