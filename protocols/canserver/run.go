// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canserver

import (
	"context"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// coreLink writes received values through core, audited as "CAN bus, <frame or link>".
type coreLink struct{ c *northbound.Core }

func (l coreLink) Write(ctx context.Context, tagID string, v any, client string) error {
	return l.c.WriteTag(ctx, tagID, v, client)
}

// Run is the CAN transmitter as the agent runs it (modbee-drivers --server can), against core's internal API
// (/api/v1/can-server/internal).
func Run(ctx context.Context, c *northbound.Core, version string, logf func(string, ...any)) error {
	s := New(coreLink{c}, logf)
	logf("ModBee CAN transmitter %s starting", version)
	northbound.RunBus(ctx, c, s, func(c Config) int { return len(c.Points) }, func() any { return s.Status() }, logf)
	return nil
}
