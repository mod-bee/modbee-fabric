// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// setup is a session as it is asked for, and as the adapter process is given it.
type setup struct {
	Server       string   `json:"server"`
	PeerKey      string   `json:"peerKey"`
	Address      string   `json:"address"`
	PeerAddress  string   `json:"peerAddress"`
	Networks     []string `json:"networks"`
	AllowOverlap bool     `json:"allowOverlap,omitempty"`
}

// config checks every field of a session.
func (s setup) config(key vpn.Key) (vpn.ClientConfig, error) {
	c := vpn.ClientConfig{Key: key, Server: s.Server, AllowOverlap: s.AllowOverlap}
	var err error
	if key == (vpn.Key{}) {
		return c, errors.New("the session has no key")
	}
	if c.PeerKey, err = vpn.ParseKey(s.PeerKey); err != nil || c.PeerKey == (vpn.Key{}) {
		return c, errors.New("peerKey is not a WireGuard key")
	}
	if c.PeerKey == key.Public() {
		return c, errors.New("peerKey is this session's own key")
	}
	if s.Server == "" {
		return c, errors.New("server is blank: it is the VPN server's host and port")
	}
	if c.Address, err = netip.ParseAddr(s.Address); err != nil || !c.Address.Is4() {
		return c, fmt.Errorf("address %q is not an IPv4 address", s.Address)
	}
	if c.PeerAddress, err = netip.ParseAddr(s.PeerAddress); err != nil || !c.PeerAddress.Is4() {
		return c, fmt.Errorf("peerAddress %q is not an IPv4 address", s.PeerAddress)
	}
	for _, n := range s.Networks {
		if _, err := network(n); err != nil {
			return c, err
		}
		c.Networks = append(c.Networks, vpn.Network{CIDR: n})
	}
	return c, nil
}

// network reads a network; a single address is a network of one.
func network(s string) (netip.Prefix, error) {
	t := strings.TrimSpace(s)
	if !strings.Contains(t, "/") {
		t += "/32"
	}
	p, err := netip.ParsePrefix(t)
	if err != nil || !p.Addr().Is4() {
		return p, fmt.Errorf("%q is not a network: write it as 192.168.1.0/24", s)
	}
	return p.Masked(), nil
}

// reaches says whether an address is the device's own or on one of the session's networks.
func (s setup) reaches(a netip.Addr) bool {
	if a.String() == s.PeerAddress {
		return true
	}
	for _, n := range s.Networks {
		if p, err := network(n); err == nil && p.Contains(a) {
			return true
		}
	}
	return false
}

// tunnel is an open session, in this program, on an adapter of its own or on one another process holds.
type tunnel interface {
	// adapter is the network adapter's name (blank: none).
	adapter() string
	link() (vpn.Link, error)
	// follow says when the other end starts and stops answering, until the tunnel ends; then it gives the reason (nil:
	// it was closed).
	follow(changed func(up bool)) *fault
	close()
}

// local is a session this process holds.
type local struct {
	name   string
	linkOf func() vpn.Link
	end    func()
	done   <-chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

func openProgram(c vpn.ClientConfig) (*local, *vpn.Client, error) {
	v, err := vpn.NewClient(c)
	if err != nil {
		return nil, nil, err
	}
	t := &local{linkOf: v.Link, end: v.Close}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	return t, v, nil
}

func openAdapter(c vpn.ClientConfig) (tunnel, error) {
	v, err := vpn.NewAdapter(c)
	if err != nil {
		return nil, err
	}
	t := &local{name: v.Name(), linkOf: v.Link, end: v.Close, done: v.Done()}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	return t, nil
}

func (t *local) adapter() string         { return t.name }
func (t *local) link() (vpn.Link, error) { return t.linkOf(), nil }
func (t *local) close()                  { t.cancel(); t.end() }

// follow looks at the tunnel in this process's memory: WireGuard tells nobody of a handshake, and that the other end
// stopped answering is the passing of time itself.
func (t *local) follow(changed func(up bool)) *fault {
	up := false
	for {
		wait := 250 * time.Millisecond
		if up {
			wait = 2 * time.Second
		}
		select {
		case <-t.ctx.Done():
			return nil
		case <-t.done:
			if t.ctx.Err() != nil {
				return nil
			}
			// What was added beside the adapter goes too.
			t.end()
			return failed(codeAdapter, "The network adapter was removed.")
		case <-time.After(wait):
		}
		if now := t.linkOf().Up; now != up {
			up = now
			changed(up)
		}
	}
}
