// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

// Neighbour is a device this computer knows on one of its own networks: whose hardware address goes with an address.
type Neighbour struct {
	Addr netip.Addr
	MAC  net.HardwareAddr
	// Sure: it was heard from just now. Else it is what the system remembers.
	Sure bool
}

// ErrNotOnWire: the address is on no network of this computer, so who has it cannot be asked: a router is between.
var ErrNotOnWire = errors.New("the address is on none of this computer's own networks")

// WhoHas asks a network of this computer who has an address: nobody, one, or more than one where two devices use it. all
// is false where the system gives a single answer, so a second device would not show.
func WhoHas(ctx context.Context, to netip.Addr, wait time.Duration) (macs []net.HardwareAddr, all bool, err error) {
	to = to.Unmap()
	ports, err := Adapters()
	if err != nil {
		return nil, false, err
	}
	if a, ok := own(ports, to); ok {
		return []net.HardwareAddr{a.MAC}, false, nil
	}
	a, network, ok := wire(ports, to)
	if !ok || len(a.MAC) != 6 {
		return nil, false, ErrNotOnWire
	}
	macs, err = askWire(ctx, a, network.Addr(), to, wait)
	if !errors.Is(err, ErrNotAllowed) {
		return macs, err == nil && asksAll, err
	}
	if _, err := Echo(ctx, to, 0, wait); err != nil {
		return nil, false, err
	}
	mac, err := holder(ctx, a, network.Addr(), to)
	if mac != nil {
		macs = []net.HardwareAddr{mac}
	}
	return macs, false, err
}

// Who is the hardware address of who has an address that was just sent something, as the system learnt it: nil where
// nobody has it. near is false where the address is on none of these network ports' own networks.
func Who(ctx context.Context, ports []Adapter, to netip.Addr) (mac net.HardwareAddr, near bool, err error) {
	a, network, near := wire(ports, to)
	if !near {
		return nil, false, nil
	}
	mac, err = holder(ctx, a, network.Addr(), to)
	return mac, true, err
}
