// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

var (
	// ErrNeedsAdmin: the system lets only an administrator make a network adapter or a route.
	ErrNeedsAdmin = errors.New("a network adapter for the VPN needs administrator rights")
	// ErrNoWintun: Windows makes the adapter through wintun.dll, and it is not there.
	ErrNoWintun = errors.New("wintun.dll is missing: it must be in the same folder as this program")
	// errExists: the computer has a route to exactly that network already.
	errExists = errors.New("there is a route to that network already")
)

// OverlapError: a network of the session has addresses this computer reaches another way now, so routing it into the
// tunnel would cut the computer off from its own machines there.
type OverlapError struct {
	// Network is the session's, Own the computer's, On the computer's adapter to it (blank: not known).
	Network, Own, On string
}

func (e *OverlapError) Error() string {
	on := ""
	if e.On != "" {
		on = " (" + e.On + ")"
	}
	return fmt.Sprintf("the network %s at the other end has addresses in common with %s%s, which this computer reaches another way", e.Network, e.Own, on)
}

// widest is the shortest prefix that counts as a network: a shorter one is a default route, or a part of one.
const widest = 8

// route is one IPv4 route of the computer.
type route struct {
	to netip.Prefix
	// via is the gateway (not valid: the machines are on the adapter's own network).
	via netip.Addr
	// src is the address the computer uses on it (not valid: the system chooses).
	src netip.Addr
	// on is the adapter's index, name its name.
	on   int
	name string
	// ours: a session added it (computer.add marks them all).
	ours bool
}

// computer is what an Adapter needs of the system it runs on.
type computer interface {
	// ready says what is missing before an adapter can be made; rights are found out by trying.
	ready() error
	// routes are the networks the computer reaches now.
	routes() ([]route, error)
	// best is the route to an address now; false: the address is the computer's own, or there is none.
	best(netip.Addr) (route, bool, error)
	// tunnel makes an adapter and says its index. Closing it removes it, its address and the routes on it.
	tunnel() (tun.Device, int, error)
	// address gives the adapter its one address and puts it to work.
	address(t tun.Device, on int, a netip.Addr) error
	// add adds a route until the computer restarts, marked as a session's; errExists: there is one to exactly that network already.
	add(route) error
	remove(route) error
}

// Adapter is a session at the person's computer as a network adapter: every program on the computer reaches the
// device and its networks at their own addresses. It needs administrator rights.
//
// Nothing at the other end reaches this computer by itself (fence). Only the session's networks and the device's address are routed to it. The default route and the name servers stay
// as they are. Where AllowOverlap lets it take a network the computer is on, the computer's own machines at those
// addresses are out of reach until Close; a wider network leaves the computer's own, narrower ones alone.
type Adapter struct {
	dev  *device.Device
	name string
	undo []func()
	once sync.Once
}

// NewAdapter opens a session as a network adapter. When it fails, nothing of it stays on the computer.
func NewAdapter(c ClientConfig) (*Adapter, error) { return newAdapter(c, thisComputer()) }

// CheckAdapter says what would stop NewAdapter other than missing rights: *OverlapError, ErrNoWintun, an address that
// is none. It needs no administrator rights and changes nothing.
func CheckAdapter(c ClientConfig) error {
	pc := thisComputer()
	if err := pc.ready(); err != nil {
		return err
	}
	_, _, err := plan(c, pc)
	return err
}

// ResolveServer finds the address of a VPN server given as host:port.
func ResolveServer(server string) (netip.AddrPort, error) { return resolve(server) }

func newAdapter(c ClientConfig, pc computer) (*Adapter, error) {
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	if err := pc.ready(); err != nil {
		return nil, err
	}
	at, err := resolve(c.Server)
	if err != nil {
		return nil, err
	}
	if err := sweep(pc); err != nil {
		return nil, err
	}
	nets, routed, err := plan(c, pc)
	if err != nil {
		return nil, err
	}
	keep, err := serverRoute(at.Addr(), routed, c, pc)
	if err != nil {
		return nil, err
	}
	t, on, err := pc.tunnel()
	if err != nil {
		return nil, err
	}
	a := &Adapter{}
	if a.name, err = t.Name(); err == nil {
		err = pc.address(t, on, c.Address)
	}
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	if c.At.IsValid() {
		t = newMoved(t, c.At, nets[0])
	}
	if a.dev, err = startWireGuard(newFence(t, c.Address), c.Key, c.PeerKey, at.String(), append(nets, netip.PrefixFrom(c.PeerAddress, 32)), c.Logf); err != nil {
		return nil, err
	}
	// The device's address goes first: by it other sessions know that this one lives (sweep).
	device := len(routed) - 1
	if err = a.route(pc, route{to: routed[device], src: c.Address, on: on, name: a.name}); err != nil {
		a.Close()
		if errors.Is(err, errExists) {
			return nil, &OverlapError{Network: routed[device].String(), Own: routed[device].String()}
		}
		return nil, fmt.Errorf("the route to %s: %w", routed[device], err)
	}
	if keep != nil {
		// The server's own route may be there already; then it is not this session's to remove.
		if err = a.route(pc, *keep); err != nil && !errors.Is(err, errExists) {
			a.Close()
			return nil, fmt.Errorf("the route to the VPN server %s: %w", at.Addr(), err)
		}
	}
	for _, n := range routed[:device] {
		if err = a.route(pc, route{to: n, src: c.Address, on: on, name: a.name}); err != nil {
			a.Close()
			if errors.Is(err, errExists) {
				// Another session took these addresses.
				return nil, &OverlapError{Network: whole(append(nets, c.At), n).String(), Own: n.String()}
			}
			return nil, fmt.Errorf("the route to %s: %w", n, err)
		}
	}
	return a, nil
}

func (a *Adapter) route(pc computer, r route) error {
	if err := pc.add(r); err != nil {
		return err
	}
	a.undo = append(a.undo, func() { _ = pc.remove(r) })
	return nil
}

// sweep removes the way to a VPN server that a session left on the computer when its program was killed: on another
// network it would lead nowhere. A session that lives has its device's address routed too.
func sweep(pc computer) error {
	rs, err := pc.routes()
	if err != nil {
		return fmt.Errorf("this computer's networks: %w", err)
	}
	for _, r := range leftBehind(rs) {
		if err := pc.remove(r); err != nil {
			return fmt.Errorf("removing the route to %s that an earlier session left: %w", r.to, err)
		}
	}
	return nil
}

// leftBehind are the routes that sweep removes: to one address, on an adapter that is no tunnel's (a tunnel's routes went
// with it, so one that is there belongs to another program that marks its routes the same way).
func leftBehind(rs []route) []route {
	var left []route
	for _, r := range rs {
		if r.ours && tunnel.Contains(r.to.Addr()) {
			return nil
		}
		if r.ours && r.to.Bits() == 32 && !strings.HasPrefix(r.name, "utun") {
			left = append(left, r)
		}
	}
	return left
}

// plan checks a session and works out its networks and what is routed to the adapter for them.
func plan(c ClientConfig, pc computer) (nets, routed []netip.Prefix, err error) {
	if nets, err = parseNetworks(c.Networks); err != nil {
		return nil, nil, err
	}
	for _, a := range []netip.Addr{c.Address, c.PeerAddress} {
		if !a.Is4() || refused(a) {
			return nil, nil, fmt.Errorf("%q is not an address for the tunnel", a)
		}
	}
	if c.Address == c.PeerAddress {
		return nil, nil, errors.New("both ends of the tunnel have the same address")
	}
	for _, n := range nets {
		if n.Bits() < widest {
			return nil, nil, fmt.Errorf("%s is too wide: a network of a session is /%d or narrower", n, widest)
		}
		for _, p := range never {
			if p.Overlaps(n) {
				return nil, nil, fmt.Errorf("%s cannot be reached through a VPN", n)
			}
		}
		if n.Contains(c.Address) || n.Contains(c.PeerAddress) {
			return nil, nil, fmt.Errorf("the tunnel's own addresses are in %s", n)
		}
	}
	lead := nets
	if c.At.IsValid() {
		if len(nets) != 1 || c.At.Bits() != nets[0].Bits() || c.At != c.At.Masked() || !c.At.Addr().Is4() || c.At.Contains(c.Address) || c.At.Contains(c.PeerAddress) {
			return nil, nil, fmt.Errorf("%s cannot stand for the session's network: it takes one network of the same size", c.At)
		}
		for _, p := range never {
			if p.Overlaps(c.At) {
				return nil, nil, fmt.Errorf("nothing can be shown at %s", c.At)
			}
		}
		lead = []netip.Prefix{c.At}
	}
	present, err := pc.routes()
	if err != nil {
		return nil, nil, fmt.Errorf("this computer's networks: %w", err)
	}
	left := leftBehind(present)
	present = networksOf(slices.DeleteFunc(present, func(r route) bool { return slices.Contains(left, r) }))
	for _, n := range widestOnly(lead) {
		same := false
		for _, p := range present {
			if !p.to.Overlaps(n) {
				continue
			}
			if !c.AllowOverlap {
				return nil, nil, &OverlapError{Network: n.String(), Own: p.to.String(), On: p.name}
			}
			same = same || p.to == n
		}
		if same && n.Bits() < 32 {
			// The two halves of a network go before the computer's route to the whole of it, which stays as it is.
			routed = append(routed, halves(n)...)
			continue
		}
		routed = append(routed, n)
	}
	return nets, append(routed, netip.PrefixFrom(c.PeerAddress, 32)), nil
}

// networksOf keeps the routes that lead to a network of the computer's, the widest first.
func networksOf(rs []route) []route {
	var out []route
	for _, r := range rs {
		if r.to.Bits() >= widest && !refused(r.to.Addr()) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].to.Bits() < out[b].to.Bits() })
	return out
}

// widestOnly leaves out each network that is part of another, and doubles.
func widestOnly(nets []netip.Prefix) []netip.Prefix {
	sorted := append([]netip.Prefix(nil), nets...)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].Bits() < sorted[b].Bits() })
	var out []netip.Prefix
next:
	for _, n := range sorted {
		for _, o := range out {
			if o.Contains(n.Addr()) {
				continue next
			}
		}
		out = append(out, n)
	}
	return out
}

// whole is the network of the session that a route is for.
func whole(nets []netip.Prefix, routed netip.Prefix) netip.Prefix {
	for _, n := range nets {
		if n.Bits() <= routed.Bits() && n.Contains(routed.Addr()) {
			return n
		}
	}
	return routed
}

func halves(n netip.Prefix) []netip.Prefix {
	b := n.Bits() + 1
	hi := n.Addr().As4()
	hi[(b-1)/8] |= 0x80 >> ((b - 1) % 8)
	return []netip.Prefix{netip.PrefixFrom(n.Addr(), b), netip.PrefixFrom(netip.AddrFrom4(hi), b)}
}

// serverRoute is the route the VPN server needs of its own to stay outside the tunnel it carries; nil: none, as
// nothing routed to the adapter has its address.
func serverRoute(server netip.Addr, routed []netip.Prefix, c ClientConfig, pc computer) (*route, error) {
	if server == c.PeerAddress || server == c.Address {
		return nil, fmt.Errorf("the VPN server's address %s is one of the tunnel's own", server)
	}
	covered := false
	for _, n := range routed {
		covered = covered || n.Contains(server)
	}
	if !covered {
		return nil, nil
	}
	r, ok, err := pc.best(server)
	if err != nil {
		return nil, fmt.Errorf("the VPN server %s is in a network of the session, and its present route is not known: %w", server, err)
	}
	if !ok {
		return nil, nil
	}
	r.to, r.src, r.ours = netip.PrefixFrom(server, 32), netip.Addr{}, false
	return &r, nil
}

// Name is the adapter's name on this computer.
func (a *Adapter) Name() string { return a.name }

// Link is how the tunnel is doing now.
func (a *Adapter) Link() Link { return linkOf(a.dev) }

// Done is closed once the tunnel has stopped: by Close, or because the adapter was taken away.
func (a *Adapter) Done() <-chan struct{} { return a.dev.Wait() }

// Close ends the session and removes the adapter and everything added for it.
func (a *Adapter) Close() {
	a.once.Do(func() {
		for i := len(a.undo) - 1; i >= 0; i-- {
			a.undo[i]()
		}
		a.dev.Close()
	})
}
