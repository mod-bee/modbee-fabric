// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"net"
	"net/netip"
	"slices"
)

// Adapter is one of this computer's network ports.
type Adapter struct {
	Index int
	Name  string
	MAC   net.HardwareAddr
	// On: it is switched on. Cable: something is at the other end of its cable, or it has no cable to speak of.
	On, Cable bool
	// Mbit is its speed; 0 where the system does not say.
	Mbit     int
	Networks []netip.Prefix
	// Router is where it sends what is for no network of this computer; not valid where it has none.
	Router netip.Addr
}

// Adapters are this computer's network ports with their IPv4 addresses, the loopback left out.
func Adapters() ([]Adapter, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	routers := routers()
	var out []Adapter
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 {
			continue
		}
		a := Adapter{Index: i.Index, Name: i.Name, MAC: i.HardwareAddr, On: i.Flags&net.FlagUp != 0, Cable: i.Flags&net.FlagRunning != 0, Mbit: speed(i.Name), Router: routers[i.Index]}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, x := range addrs {
			if n, ok := x.(*net.IPNet); ok && n.IP.To4() != nil {
				ones, _ := n.Mask.Size()
				ip, _ := netip.AddrFromSlice(n.IP.To4())
				a.Networks = append(a.Networks, netip.PrefixFrom(ip, ones))
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// wire is the adapter whose own network `to` is on, and that network: the narrowest where several hold it.
func wire(all []Adapter, to netip.Addr) (Adapter, netip.Prefix, bool) {
	var best Adapter
	var network netip.Prefix
	for _, a := range all {
		for _, n := range a.Networks {
			// One that is up goes before one that is not: the packets take that one.
			if n.Contains(to) && (!network.IsValid() || a.On && a.Cable && !(best.On && best.Cable) || n.Bits() > network.Bits()) {
				best, network = a, n
			}
		}
	}
	return best, network.Masked(), network.IsValid()
}

// On is the adapter a network is on, and whether there is one: the packets for it need no router.
func On(all []Adapter, network netip.Prefix) (Adapter, bool) {
	a, at, ok := wire(all, network.Addr())
	return a, ok && at.Bits() <= network.Bits()
}

// own says whether `to` is this computer's own address.
func own(all []Adapter, to netip.Addr) (Adapter, bool) {
	for _, a := range all {
		if slices.ContainsFunc(a.Networks, func(n netip.Prefix) bool { return n.Addr() == to }) {
			return a, true
		}
	}
	return Adapter{}, false
}
