// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"

	netroute "golang.org/x/net/route"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// darwin is a Mac: its routes are read from the kernel and set with the system's own route and ifconfig.
type darwin struct{}

func thisComputer() computer { return darwin{} }

func (darwin) ready() error { return nil }

func (darwin) tunnel() (tun.Device, int, error) {
	// With it set, wireguard-go writes the adapter's name to the file it names, here with an administrator's rights.
	os.Unsetenv("WG_TUN_NAME_FILE")
	t, err := tun.CreateTUN("utun", MTU)
	if err != nil {
		return nil, 0, rights(err)
	}
	name, err := t.Name()
	if err == nil {
		var i *net.Interface
		if i, err = net.InterfaceByName(name); err == nil {
			return t, i.Index, nil
		}
	}
	_ = t.Close()
	return nil, 0, err
}

func rights(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return ErrNeedsAdmin
	}
	return err
}

func (darwin) address(t tun.Device, _ int, a netip.Addr) error {
	name, err := t.Name()
	if err != nil {
		return err
	}
	return system("/sbin/ifconfig", name, "inet", a.String(), a.String(), "netmask", "255.255.255.255", "up")
}

// add marks the route with the flag the system leaves to programs that set routes.
func (darwin) add(r route) error { return routeCommand("add", r, "-proto1") }

func (darwin) remove(r route) error { return routeCommand("delete", r) }

func routeCommand(verb string, r route, more ...string) error {
	args := []string{"-q", "-n", verb, "-inet", r.to.String()}
	if r.via.IsValid() {
		args = append(args, r.via.String())
	} else {
		args = append(args, "-interface", r.name)
	}
	return system("/sbin/route", append(args, more...)...)
}

// system runs one of the system's programs. route ends with 0 on some failures and only says them.
func system(program string, args ...string) error {
	b, err := exec.Command(program, args...).CombinedOutput()
	said := strings.TrimSpace(string(b))
	switch {
	case strings.Contains(said, "File exists"):
		return errExists
	case strings.Contains(said, "must be root"), strings.Contains(said, "not permitted"), strings.Contains(said, "ermission denied"):
		return ErrNeedsAdmin
	case err != nil, strings.Contains(said, "not in table"), strings.Contains(said, "bad address"), strings.Contains(said, "unreachable"):
		return fmt.Errorf("%s %s: %s", program, strings.Join(args, " "), said)
	}
	return nil
}

func (darwin) routes() ([]route, error) {
	b, err := netroute.FetchRIB(unix.AF_INET, netroute.RIBTypeRoute, 0)
	if err != nil {
		return nil, err
	}
	ms, err := netroute.ParseRIB(netroute.RIBTypeRoute, b)
	if err != nil {
		return nil, err
	}
	names := map[int]string{}
	if ifs, err := net.Interfaces(); err == nil {
		for _, i := range ifs {
			names[i.Index] = i.Name
		}
	}
	var out []route
	for _, m := range ms {
		rm, ok := m.(*netroute.RouteMessage)
		// A route cloned for one neighbour, or for one adapter only, says nothing the route it comes from does not.
		if !ok || rm.Flags&unix.RTF_UP == 0 || rm.Flags&(unix.RTF_WASCLONED|unix.RTF_IFSCOPE|unix.RTF_LLINFO|unix.RTF_LOCAL|unix.RTF_BROADCAST|unix.RTF_MULTICAST) != 0 {
			continue
		}
		if r, ok := readRoute(rm); ok {
			r.name = names[r.on]
			out = append(out, r)
		}
	}
	return out, nil
}

func readRoute(m *netroute.RouteMessage) (route, bool) {
	r := route{on: m.Index, ours: m.Flags&unix.RTF_PROTO1 != 0}
	if len(m.Addrs) <= unix.RTAX_GATEWAY {
		return r, false
	}
	to, ok := m.Addrs[unix.RTAX_DST].(*netroute.Inet4Addr)
	if !ok {
		return r, false
	}
	bits := 32
	if m.Flags&unix.RTF_HOST == 0 {
		bits = 0
		if len(m.Addrs) > unix.RTAX_NETMASK {
			if mask, ok := m.Addrs[unix.RTAX_NETMASK].(*netroute.Inet4Addr); ok {
				bits, _ = net.IPMask(mask.IP[:]).Size()
			}
		}
	}
	if gw, ok := m.Addrs[unix.RTAX_GATEWAY].(*netroute.Inet4Addr); ok && m.Flags&unix.RTF_GATEWAY != 0 {
		r.via = netip.AddrFrom4(gw.IP)
	}
	r.to = netip.PrefixFrom(netip.AddrFrom4(to.IP), bits).Masked()
	return r, true
}

func (d darwin) best(a netip.Addr) (route, bool, error) {
	rs, err := d.routes()
	if err != nil {
		return route{}, false, err
	}
	r, ok := longest(rs, a)
	return r, ok && r.name != "lo0", nil
}

// longest is the route with the longest prefix that has an address; the first of equal ones.
func longest(rs []route, a netip.Addr) (route, bool) {
	var best route
	found := false
	for _, r := range rs {
		if r.to.Contains(a) && (!found || r.to.Bits() > best.to.Bits()) {
			best, found = r, true
		}
	}
	return best, found
}
