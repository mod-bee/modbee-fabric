// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package netprobe asks a plant's network polite questions: a ping, who has an address, whether a port opens, which way
// packets take. Its own sockets do it, never the system's command line, so an answer is a number or a reason on every
// platform. Everything it sends goes through one Budget: old devices have been stopped by a scan that was too fast.
package netprobe

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

// Answer is what came back for one echo request.
type Answer string

const (
	// Replied: the address answered.
	Replied Answer = "reply"
	// Expired: a router on the way says the packet had passed as many as it may (Echo's hops): `From` is that router.
	Expired Answer = "expired"
	// NoWay: a router, or this computer (From is not valid), says it has no way there.
	NoWay Answer = "no-way"
	// NoHost: somebody on the last network, or this computer, says nobody has the address.
	NoHost Answer = "no-host"
	// Forbidden: a firewall on the way says it lets no such packet pass.
	Forbidden Answer = "forbidden"
	// Silent: nothing came back in time.
	Silent Answer = "silent"
)

// Echoed is one echo request's answer.
type Echoed struct {
	Answer Answer
	// From is who answered; not valid when nobody did, or when this computer's own system refused.
	From netip.Addr
	Took time.Duration
}

// ErrNotAllowed: this program may not ping here (the system's settings give it no ICMP socket).
var ErrNotAllowed = errors.New("this program is not allowed to ping on this computer")

// size is an echo request's data: small, as every device takes it.
const size = 32

// Echo sends one ping to an IPv4 address and waits for its answer up to `wait`. hops 0: as many routers as the system lets
// a packet pass; else at most so many, for finding the way.
func Echo(ctx context.Context, to netip.Addr, hops int, wait time.Duration) (Echoed, error) {
	to = to.Unmap()
	if !to.Is4() {
		return Echoed{}, errors.New("only an IPv4 address can be pinged")
	}
	if err := ctx.Err(); err != nil {
		return Echoed{}, err
	}
	return echo(ctx, to, hops, wait)
}

// unreachable words an ICMP "destination unreachable" by its code (RFC 792, RFC 1812).
func unreachable(code byte) Answer {
	switch code {
	case 1, 7, 12:
		return NoHost
	case 9, 10, 13:
		return Forbidden
	}
	return NoWay
}
