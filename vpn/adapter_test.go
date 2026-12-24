// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"golang.zx2c4.com/wireguard/tun"
)

// paper is a computer on paper: its routes are a list, and the step named in `fails` does.
type paper struct {
	present []route
	fails   string
	open    int
	made    int
}

var errPaper = errors.New("the test's failure")

type paperTun struct {
	*netTun
	pc     *paper
	on     int
	closed bool
}

func (t *paperTun) Close() error {
	if !t.closed {
		t.closed = true
		t.pc.open--
		// As on a real computer, the routes on an adapter go with it.
		t.pc.present = slices.DeleteFunc(t.pc.present, func(r route) bool { return r.on == t.on })
	}
	return t.netTun.Close()
}

func (p *paper) ready() error             { return nil }
func (p *paper) routes() ([]route, error) { return slices.Clone(p.present), nil }

func (p *paper) best(a netip.Addr) (route, bool, error) {
	var b route
	ok := false
	for _, r := range p.present {
		if r.to.Contains(a) && (!ok || r.to.Bits() > b.to.Bits()) {
			b, ok = r, true
		}
	}
	return b, ok, nil
}

func (p *paper) tunnel() (tun.Device, int, error) {
	if p.fails == "tunnel" {
		return nil, 0, errPaper
	}
	nt, err := newNetTun(personAddr, false)
	p.open++
	p.made++
	return &paperTun{netTun: nt, pc: p, on: 100 + p.made}, 100 + p.made, err
}

func (p *paper) address(tun.Device, int, netip.Addr) error {
	if p.fails == "address" {
		return errPaper
	}
	return nil
}

func (p *paper) add(r route) error {
	if p.fails == r.to.String() {
		return errPaper
	}
	for _, o := range p.present {
		if o.to == r.to {
			return errExists
		}
	}
	r.ours = true
	p.present = append(p.present, r)
	return nil
}

func (p *paper) remove(r route) error {
	p.present = slices.DeleteFunc(p.present, func(o route) bool { return o.to == r.to && o.on == r.on })
	return nil
}

func (p *paper) to() []string {
	var out []string
	for _, r := range p.present {
		out = append(out, r.to.String())
	}
	return out
}

// office is a computer on 192.168.1.0/24 with its way out over 192.168.1.1.
func office() *paper {
	gw := netip.MustParseAddr("192.168.1.1")
	return &paper{present: []route{
		{to: netip.MustParsePrefix("0.0.0.0/0"), via: gw, on: 2, name: "eth0"},
		{to: netip.MustParsePrefix("192.168.1.0/24"), on: 2, name: "eth0"},
	}}
}

func sessionTo(server string, nets ...string) ClientConfig {
	k, _ := NewKey()
	p, _ := NewKey()
	c := ClientConfig{Key: k, PeerKey: p.Public(), Server: server, Address: personAddr, PeerAddress: siteAddr}
	for _, n := range nets {
		c.Networks = append(c.Networks, Network{CIDR: n})
	}
	return c
}

func TestAnAdapterRoutesTheSessionsNetworksAndNothingElse(t *testing.T) {
	pc := office()
	before := pc.to()
	a, err := newAdapter(sessionTo("203.0.113.5:51820", "10.20.0.0/16", "10.20.30.0/24", "172.20.1.7"), pc)
	if err != nil {
		t.Fatal(err)
	}
	if want := append(slices.Clone(before), "100.64.7.1/32", "10.20.0.0/16", "172.20.1.7/32"); !slices.Equal(pc.to(), want) {
		t.Fatalf("routes %v, want %v", pc.to(), want)
	}
	a.Close()
	a.Close()
	if !slices.Equal(pc.to(), before) || pc.open != 0 {
		t.Fatalf("left behind: %v, adapters %d", pc.to(), pc.open)
	}
}

func TestAnAdapterRefusesTheComputersOwnNetwork(t *testing.T) {
	for _, n := range []string{"192.168.1.0/24", "192.168.0.0/16", "192.168.1.10"} {
		pc := office()
		_, err := newAdapter(sessionTo("203.0.113.5:51820", n), pc)
		var o *OverlapError
		if !errors.As(err, &o) || o.Own != "192.168.1.0/24" || o.On != "eth0" || !strings.HasPrefix(o.Network, strings.Split(n, "/")[0]) {
			t.Errorf("%s: %v", n, err)
		}
		if len(pc.present) != 2 || pc.open != 0 {
			t.Errorf("%s: something was set up", n)
		}
	}
	// Allowed, the halves of the network win over the computer's route to all of it.
	pc := office()
	c := sessionTo("203.0.113.5:51820", "192.168.1.0/24")
	c.AllowOverlap = true
	a, err := newAdapter(c, pc)
	if err != nil {
		t.Fatal(err)
	}
	if got := pc.to()[2:]; !slices.Equal(got, []string{"100.64.7.1/32", "192.168.1.0/25", "192.168.1.128/25"}) {
		t.Errorf("routes %v", got)
	}
	// A second session to the same addresses is told so and leaves the first alone.
	var o *OverlapError
	c.Address, c.PeerAddress = netip.MustParseAddr("100.64.8.2"), netip.MustParseAddr("100.64.8.1")
	if _, err := newAdapter(c, pc); !errors.As(err, &o) || o.Network != "192.168.1.0/24" || pc.open != 1 || len(pc.present) != 5 {
		t.Errorf("a second session to the same network: %v, routes %v", err, pc.to())
	}
	a.Close()
	if len(pc.present) != 2 || pc.open != 0 {
		t.Errorf("left behind: %v", pc.to())
	}
}

func TestTheServerKeepsItsWayWhenItIsInARoutedNetwork(t *testing.T) {
	pc := office()
	a, err := newAdapter(sessionTo("10.1.2.3:51820", "10.0.0.0/8"), pc)
	if err != nil {
		t.Fatal(err)
	}
	r, _, _ := pc.best(netip.MustParseAddr("10.1.2.3"))
	if r.to.Bits() != 32 || r.on != 2 || r.via.String() != "192.168.1.1" {
		t.Errorf("the server is reached by %+v", r)
	}
	a.Close()
	if len(pc.present) != 2 {
		t.Errorf("left behind: %v", pc.to())
	}
	// A route to the server that was there before stays.
	pc.present = append(pc.present, route{to: netip.MustParsePrefix("10.1.2.3/32"), via: netip.MustParseAddr("192.168.1.9"), on: 2, name: "eth0"})
	c := sessionTo("10.1.2.3:51820", "10.0.0.0/8")
	c.AllowOverlap = true
	if a, err = newAdapter(c, pc); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if len(pc.present) != 3 {
		t.Errorf("the server's own route is gone: %v", pc.to())
	}
}

func TestAnAdapterThatFailsHalfWayLeavesNothing(t *testing.T) {
	for _, step := range []string{"tunnel", "address", "10.1.2.3/32", "10.0.0.0/8", "172.20.0.0/16", "100.64.7.1/32"} {
		pc := office()
		pc.fails = step
		if _, err := newAdapter(sessionTo("10.1.2.3:51820", "10.0.0.0/8", "172.20.0.0/16"), pc); !errors.Is(err, errPaper) {
			t.Errorf("%s: %v", step, err)
		}
		if len(pc.present) != 2 || pc.open != 0 {
			t.Errorf("%s: left behind %v, adapters %d", step, pc.to(), pc.open)
		}
	}
}

func TestAnAdapterTakesNoRouteThatIsNoNetwork(t *testing.T) {
	for _, n := range []string{"0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/8", "::/0", "100.64.0.0/10", "rubbish"} {
		pc := office()
		c := sessionTo("203.0.113.5:51820", n)
		c.AllowOverlap = true
		if _, err := newAdapter(c, pc); err == nil || len(pc.present) != 2 || pc.open != 0 {
			t.Errorf("%s was taken", n)
		}
	}
	for _, a := range []netip.Addr{{}, siteAddr, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")} {
		c := sessionTo("203.0.113.5:51820", "10.0.0.0/8")
		c.Address = a
		if _, err := newAdapter(c, office()); err == nil {
			t.Errorf("the address %v was taken", a)
		}
	}
}

func TestThisComputersRoutesAreRead(t *testing.T) {
	rs, err := thisComputer().routes()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]string{}
	for _, r := range rs {
		have[r.to.String()] = r.name
	}
	for _, n := range OwnNetworks() {
		if _, ok := have[n.CIDR]; !ok {
			t.Errorf("no route to %s of %s among %v", n.CIDR, n.Name, have)
		}
	}
	if _, ok, err := thisComputer().best(netip.MustParseAddr("127.0.0.1")); ok || err != nil {
		t.Errorf("this computer itself is said to be on a network: %v %v", ok, err)
	}
}

func TestARouteThatAKilledSessionLeftIsRemovedByTheNext(t *testing.T) {
	pc := office()
	left := route{to: netip.MustParsePrefix("10.1.2.3/32"), via: netip.MustParseAddr("10.9.9.1"), on: 7, name: "wlan0", ours: true}
	other := route{to: netip.MustParsePrefix("172.30.0.0/16"), via: netip.MustParseAddr("192.168.1.9"), on: 2, name: "eth0", ours: true}
	tunnels := route{to: netip.MustParsePrefix("172.31.0.9/32"), on: 9, name: "utun4", ours: true}
	pc.present = append(pc.present, left, other, tunnels)
	if _, _, err := plan(sessionTo("10.1.2.3:51820", "10.0.0.0/8"), pc); err != nil {
		t.Errorf("before it is removed it counts as a network of the computer: %v", err)
	}
	a, err := newAdapter(sessionTo("10.1.2.3:51820", "10.0.0.0/8"), pc)
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _ := pc.best(netip.MustParseAddr("10.1.2.3")); r.via.String() != "192.168.1.1" {
		t.Errorf("the server is reached by %+v", r)
	}
	// While a session lives, its way to the server is nobody else's to remove.
	if err := sweep(pc); err != nil || len(pc.present) != 7 {
		t.Errorf("a living session's routes: %v %v", pc.to(), err)
	}
	a.Close()
	if len(pc.present) != 4 || !slices.Contains(pc.present, other) || !slices.Contains(pc.present, tunnels) {
		t.Errorf("left behind, or taken from another program: %v", pc.to())
	}
}
