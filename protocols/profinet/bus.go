// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"sync"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/l2/osport"

	"github.com/mod-bee/modbee-fabric/protocols/profinetrpc"
)

// The gateway's IO controller on an interface: one per interface for all its connections (the controller owns the
// interface's PROFINET frames), opened with the first connection and closed with the last. It shares UDP port 34964
// with the gateway's PROFINET server on the same interface (package profinetrpc).
type node struct {
	ctrl  *controller.Controller
	close func()
	refs  int
}

// port is an interface's frames and, for the controller's RPC, a UDP stack (nil: the operating system's) and the
// interface's IPv4 address.
type port struct {
	mux        *l2.Mux
	listen     controller.ListenPacketFunc
	addr, mask netip.Addr
	close      func()
}

// opener opens an interface (tests: a virtual network).
type opener func(iface string) (port, error)

// ControllerName is the gateway's NameOfStation as an IO controller (the CMInitiatorStationName of its ARs).
const ControllerName = "modbee-gateway"

func openOS(iface string) (port, error) {
	if runtime.GOOS != "linux" {
		return port{}, errors.New("PROFINET needs a Linux gateway (raw Ethernet): a gateway on Windows does not offer it")
	}
	p, err := osport.Open(iface, osport.Options{})
	if err != nil {
		return port{}, fmt.Errorf("interface %s: %w (the gateway gives its PROFINET driver CAP_NET_RAW for raw Ethernet: on Linux its service holds it, in Docker add cap_add NET_RAW)", iface, err)
	}
	addr, mask, _ := profinetrpc.InterfaceAddr(iface)
	mux := l2.NewMux(p)
	return port{mux: mux, addr: addr, mask: mask, close: func() { _ = mux.Close() }}, nil
}

type nodes struct {
	open opener
	mu   sync.Mutex
	on   map[string]*node
}

func (n *nodes) acquire(iface string) (*node, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if x, ok := n.on[iface]; ok {
		x.refs++
		return x, nil
	}
	open := n.open
	if open == nil {
		open = openOS
	}
	p, err := open(iface)
	if err != nil {
		return nil, err
	}
	rpcPort := &profinetrpc.Endpoint{Mux: p.mux, Addr: p.addr, Mask: p.mask, Listen: profinetrpc.ListenPacketFunc(p.listen), Role: profinetrpc.Controller}
	ctrl, err := controller.New(controller.Config{Mux: p.mux, ListenPacket: rpcPort.ListenPacket, StationName: ControllerName})
	if err != nil {
		p.close()
		return nil, fmt.Errorf("the IO controller on %s: %w", iface, err)
	}
	x := &node{ctrl: ctrl, refs: 1, close: func() { _ = ctrl.Close(); p.close() }}
	if n.on == nil {
		n.on = map[string]*node{}
	}
	n.on[iface] = x
	return x, nil
}

func (n *nodes) release(iface string, x *node) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if x.refs--; x.refs > 0 {
		return
	}
	if n.on[iface] == x {
		delete(n.on, iface)
	}
	x.close()
}
