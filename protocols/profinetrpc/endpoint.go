// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package profinetrpc is the RPC port (UDP 34964) of the gateway's PROFINET roles on one interface. A station answers
// PROFINET's context management on that one port: an IO device the controllers' Connect, Read, Write and Control (its
// RPC interface DeviceInterface), an IO controller the devices' ApplicationReady (ControllerInterface), which devices
// send to 34964 whatever port the Connect request announced. The gateway runs its IO connections (the controller) and
// its PROFINET server (the device) in two processes, and the IP stack gives a UDP port to one socket: the first role on
// the interface opens it there, and a role that finds it taken serves it from the interface's frames (its raw socket
// already receives every frame) through a user-space IPv4 stack with the interface's address. Each role takes only the
// requests for its own RPC interface and leaves the others unanswered, so every request is answered once, by its role.
package profinetrpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/netstack"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
)

// ListenPacketFunc opens a UDP socket; net.ListenConfig.ListenPacket, netstack.Stack.ListenPacket and the
// controller's and device's ListenPacket have this signature.
type ListenPacketFunc func(ctx context.Context, network, address string) (net.PacketConn, error)

// Role is the PROFINET role whose RPC requests a socket takes.
type Role int

const (
	// Controller takes the requests to ControllerInterface (a device's ApplicationReady).
	Controller Role = iota
	// Device takes every other request (Connect, Read, Write, Control, Release, an endpoint lookup).
	Device
)

func (r Role) String() string {
	if r == Controller {
		return "IO controller"
	}
	return "IO device"
}

// takes reports whether a datagram on the RPC port is the role's.
func (r Role) takes(b []byte) bool {
	h, _, err := rpc.DecodeHeader(b)
	toController := err == nil && h.Iface == pnio.ControllerInterface
	return toController == (r == Controller)
}

// Endpoint opens one role's sockets on an interface.
type Endpoint struct {
	// Mux is the interface's frames; Addr and Mask its IPv4 address, for the user-space stack.
	Mux        *l2.Mux
	Addr, Mask netip.Addr
	// Listen opens sockets on the IP stack (nil: the operating system's).
	Listen ListenPacketFunc
	Role   Role
	// Logf logs where the RPC port is served (nil: nothing).
	Logf func(string, ...any)
	// Retry is how often a role serving from the frames tries to hold the IP stack's RPC port while no other role
	// does, so that the stack does not refuse the requests the role answers (zero: 2 s).
	Retry time.Duration
}

// ListenPacket opens the role's RPC server socket for the RPC port, and any other socket on the IP stack.
func (e *Endpoint) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	listen := e.Listen
	if listen == nil {
		lc := &net.ListenConfig{}
		listen = lc.ListenPacket
	}
	if _, port, err := net.SplitHostPort(address); err != nil || port != strconv.Itoa(rpc.Port) {
		return listen(ctx, network, address)
	}
	c, err := listen(ctx, network, address)
	if err == nil {
		return &roleConn{PacketConn: c, role: e.Role}, nil
	}
	held := err
	if !e.Addr.IsValid() {
		return nil, fmt.Errorf("UDP %d: %w (the interface has no IPv4 address to serve it from its frames)", rpc.Port, held)
	}
	st, err := netstack.New(e.Mux, netstack.Config{Addr: e.Addr, Mask: e.Mask})
	if err != nil {
		return nil, fmt.Errorf("UDP %d: %w; from the interface's frames: %w", rpc.Port, held, err)
	}
	c, err = st.ListenPacket(ctx, network, address)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("UDP %d: %w; from the interface's frames: %w", rpc.Port, held, err)
	}
	if e.Logf != nil {
		e.Logf("PROFINET RPC port %d: the IP stack has it (%v), so the %s serves it from the interface's frames at %s", rpc.Port, held, e.Role, e.Addr)
	}
	rc := &roleConn{PacketConn: c, role: e.Role, stop: make(chan struct{})}
	retry := e.Retry
	if retry <= 0 {
		retry = 2 * time.Second
	}
	rc.wg.Go(func() { rc.holdPort(listen, network, address, retry) })
	rc.done = func() { _ = st.Close() }
	return rc, nil
}

// roleConn is a role's RPC server socket: it reads only the role's requests.
type roleConn struct {
	net.PacketConn
	role Role
	// From the interface's frames: stop ends holdPort, done closes the user-space stack.
	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
	done func()
}

func (c *roleConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(b)
		if err != nil || c.role.takes(b[:n]) {
			return n, addr, err
		}
	}
}

func (c *roleConn) Close() error {
	err := c.PacketConn.Close()
	c.once.Do(func() {
		if c.stop != nil {
			close(c.stop)
			c.wg.Wait()
		}
		if c.done != nil {
			c.done()
		}
	})
	return err
}

// holdPort holds the IP stack's RPC port while no other role does, and drops what arrives there (the role reads the
// same datagrams from the frames): without a socket on the port the IP stack would refuse each request with an ICMP
// port unreachable.
func (c *roleConn) holdPort(listen ListenPacketFunc, network, address string, retry time.Duration) {
	t := time.NewTicker(retry)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		hold, err := listen(context.Background(), network, address)
		if err != nil {
			continue
		}
		go func() {
			<-c.stop
			_ = hold.Close()
		}()
		b := make([]byte, 2048)
		for {
			if _, _, err := hold.ReadFrom(b); err != nil {
				return
			}
		}
	}
}

// InterfaceAddr is the first IPv4 address and mask of a network interface (zero when it has none).
func InterfaceAddr(name string) (addr, mask netip.Addr, err error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return addr, mask, err
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return addr, mask, err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			addr, _ = netip.AddrFromSlice(n.IP.To4())
			mask, _ = netip.AddrFromSlice(net.IP(n.Mask).To4())
			return addr, mask, nil
		}
	}
	return addr, mask, errors.New("no IPv4 address")
}
