// SPDX-FileCopyrightText: 2026 MR Electrical \& Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
)

// Network is a network a device reaches, as a person sees it.
type Network struct {
	CIDR string `json:"cidr"`
	// Name is the device's adapter on it ("eth0"), blank for one a person gave.
	Name string `json:"name,omitempty"`
}

// Port is a port of the device itself that a session reaches at the device's own address in the tunnel.
type Port struct {
	Port uint16 `json:"port"`
	Name string `json:"name"`
}

// inside are the adapters of containers, virtual machines and other tunnels: no plant network is behind them.
var inside = []string{"docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "cni", "flannel", "cali", "podman", "lxc", "lxd", "tun", "tap", "wg", "tailscale", "zt", "utun", "awdl", "llw", "bridge", "vethernet"}

// never are the networks no session reaches, whatever a person gives: this machine's inside, link-local (a cloud
// machine's own metadata is there), multicast and broadcast.
var never = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/3"),
}

// OwnNetworks are the networks this device is on.
func OwnNetworks() []Network {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []Network
	seen := map[string]bool{}
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 || insideName(i.Name) {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() || p.Bits() == 32 || refused(p.Addr()) {
				continue
			}
			if c := p.Masked().String(); !seen[c] {
				seen[c] = true
				out = append(out, Network{CIDR: c, Name: i.Name})
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CIDR < out[b].CIDR })
	return out
}

// interfaceAddrs are the computer's own addresses, or a test's.
var interfaceAddrs = net.InterfaceAddrs

// ownAddress says whether an address is this device's own now, or one that is no single machine's on a network it is on:
// the last address, and the first, which some systems take for a broadcast too.
func ownAddress(a netip.Addr) (own, broadcast bool, err error) {
	addrs, err := interfaceAddrs()
	if err != nil {
		return false, false, err
	}
	for _, x := range addrs {
		p, err := netip.ParsePrefix(x.String())
		if err != nil || !p.Addr().Is4() {
			continue
		}
		if p.Addr() == a {
			return true, false, nil
		}
		if p.Bits() < 31 && (lastOf(p) == a || p.Masked().Addr() == a) {
			broadcast = true
		}
	}
	return false, broadcast, nil
}

// lastOf is the last address of an IPv4 network.
func lastOf(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	return netip.AddrFrom4(b)
}

func insideName(name string) bool {
	n := strings.ToLower(name)
	for _, p := range inside {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

func refused(a netip.Addr) bool {
	for _, p := range never {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseNetworks reads networks as a person writes them; a single address is a network of one.
func parseNetworks(in []Network) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(in))
	for _, n := range in {
		s := strings.TrimSpace(n.CIDR)
		if !strings.Contains(s, "/") {
			s += "/32"
		}
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("%q is not a network: write it as 192.168.1.0/24", n.CIDR)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// narrow keeps what `asked` names of `allowed`; nil: all of it, empty: none of it.
func narrow(allowed []Network, asked []string) ([]Network, error) {
	if asked == nil {
		return allowed, nil
	}
	have, err := parseNetworks(allowed)
	if err != nil {
		return nil, err
	}
	out := make([]Network, 0, len(asked))
	for _, a := range asked {
		want, err := parseNetworks([]Network{{CIDR: a}})
		if err != nil {
			return nil, err
		}
		ok := false
		for i, h := range have {
			if h.Bits() <= want[0].Bits() && h.Contains(want[0].Addr()) {
				out, ok = append(out, Network{CIDR: want[0].String(), Name: allowed[i].Name}), true
				break
			}
		}
		if !ok {
			return nil, fmt.Errorf("%s is not one of the networks this device lets people reach", a)
		}
	}
	return out, nil
}
