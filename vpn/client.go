// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"golang.zx2c4.com/wireguard/device"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// ClientConfig is one session at the person's computer.
type ClientConfig struct {
	Key     Key
	PeerKey Key
	Server  string
	// Address is the person's address in the tunnel, PeerAddress the device's.
	Address, PeerAddress netip.Addr
	Networks             []Network
	// AllowOverlap lets an Adapter take addresses this computer reaches another way now (see OverlapError).
	AllowOverlap bool
	// At is where an Adapter shows the one network of Networks at this computer, when not at its own addresses: a
	// network of the same size, in which each machine keeps its place (see moved).
	At   netip.Prefix
	Logf func(string, ...any)
}

func (c ClientConfig) allowed() ([]netip.Prefix, error) {
	nets, err := parseNetworks(c.Networks)
	return append(nets, netip.PrefixFrom(c.PeerAddress, 32)), err
}

// Client is a session at the person's computer inside the program: it changes nothing on the computer and needs no
// administrator rights. Dial and Forward reach the device and its networks. (Adapter is the one every program uses.)
type Client struct {
	dev *device.Device
	net *netTun
}

// NewClient opens a session inside the program.
func NewClient(c ClientConfig) (*Client, error) {
	allowed, err := c.allowed()
	if err != nil {
		return nil, err
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	nt, err := newNetTun(c.Address, false)
	if err != nil {
		return nil, err
	}
	d, err := startWireGuard(nt, c.Key, c.PeerKey, c.Server, allowed, c.Logf)
	if err != nil {
		return nil, err
	}
	return &Client{dev: d, net: nt}, nil
}

// Dial connects to host:port at the other end (tcp or udp); the host is an address.
func (c *Client) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !ap.Addr().Is4() {
		return nil, fmt.Errorf("%q is not an address and port, such as 192.168.1.10:5020", address)
	}
	to := tcpip.FullAddress{NIC: nicID, Addr: ap.Addr(), Port: ap.Port()}
	switch network {
	case "tcp":
		return gonet.DialContextTCP(ctx, c.net.st, to, ipv4.ProtocolNumber)
	case "udp":
		return gonet.DialUDP(c.net.st, nil, &to, ipv4.ProtocolNumber)
	}
	return nil, errors.New("only tcp and udp are carried")
}

// Forward opens a port on this computer (0: a free one) that reaches host:port at the other end; closing the listener
// ends it.
func (c *Client) Forward(port int, address string) (net.Listener, error) {
	return Forward(c.net.ctx, port, address, c.Dial)
}

// Forward opens a port on this computer (0: a free one) whose connections go on to host:port through `dial`: a
// Client's, or the computer's own where an Adapter is open. Closing the listener ends it; `ctx` ends its connections.
func Forward(ctx context.Context, port int, address string, dial func(ctx context.Context, network, address string) (net.Conn, error)) (net.Listener, error) {
	if _, err := netip.ParseAddrPort(address); err != nil {
		return nil, fmt.Errorf("%q is not an address and port, such as 192.168.1.10:5020", address)
	}
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				within, cancel := context.WithTimeout(ctx, 2*dialTimeout)
				out, err := dial(within, "tcp", address)
				cancel()
				if err != nil {
					in.Close()
					return
				}
				splice(ctx, in, out)
			}()
		}
	}()
	return l, nil
}

// Link is how the tunnel is doing now.
func (c *Client) Link() Link { return linkOf(c.dev) }

// Close ends the session.
func (c *Client) Close() { c.dev.Close() }
