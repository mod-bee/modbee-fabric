// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux && !windows

package netprobe

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"time"
)

// Elsewhere only ports are tried: a ping, a scan and who has an address say that they are not there.

const asksAll = false

func notHere(what string) error {
	return fmt.Errorf("%s is not possible on %s", what, runtime.GOOS)
}

// Neighbours: what this system remembers of its networks is not read.
func Neighbours() ([]Neighbour, error) { return nil, nil }

func speed(string) int { return 0 }

func routers() map[int]netip.Addr { return nil }

func echo(context.Context, netip.Addr, int, time.Duration) (Echoed, error) {
	return Echoed{}, notHere("a ping")
}

func askWire(context.Context, Adapter, netip.Addr, netip.Addr, time.Duration) ([]net.HardwareAddr, error) {
	return nil, notHere("asking who has an address")
}

func holder(context.Context, Adapter, netip.Addr, netip.Addr) (net.HardwareAddr, error) {
	return nil, notHere("asking who has an address")
}
