// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package network is the gateway's driver that watches a network: whether each device a point names still answers, and who
// is heard on the wire. Its one way of asking is a ping, or a port opened and closed again with nothing sent, spaced out
// by netprobe's Budget; a device that does not answer a ping and still has its address on an own network is there all the
// same. Missed answers are counted here, so that a point changes when a device is gone, not when a packet is lost.
//
// The points are ping/<address>/online, ping/<address>/ms, port/<address>:<port>/open, holder/<address> (the hardware
// address of who has it; two where two devices use it) and seen (address.go). A connection fails while the computer itself
// is off the network, its cable out: nothing is then said of the devices.
package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/netprobe"
	"github.com/mod-bee/modbee-fabric/netprobe/maker"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const answerWait = time.Second

// The keys the gateway words a network's problems by (drv.Problem); each error says the same in English.
const (
	problemNoAddress = "network-no-address" // no port of this computer is on the network
	problemNoCable   = "network-no-cable"   // the port that is on it has no cable, or is switched off
)

// wire is what is asked of the network; a test has one of its own.
type wire struct {
	adapters   func() ([]netprobe.Adapter, error)
	echo       func(ctx context.Context, to netip.Addr) (netprobe.Echoed, error)
	try        func(ctx context.Context, to netip.Addr, port uint16) (netprobe.Tried, error)
	who        func(ctx context.Context, ports []netprobe.Adapter, to netip.Addr) (net.HardwareAddr, bool, error)
	whoAll     func(ctx context.Context, to netip.Addr) ([]net.HardwareAddr, error)
	neighbours func() ([]netprobe.Neighbour, error)
}

var system = wire{
	adapters: netprobe.Adapters,
	echo: func(ctx context.Context, to netip.Addr) (netprobe.Echoed, error) {
		return netprobe.Echo(ctx, to, 0, answerWait)
	},
	try: func(ctx context.Context, to netip.Addr, port uint16) (netprobe.Tried, error) {
		return netprobe.TryPort(ctx, to, port, 3*answerWait)
	},
	who: netprobe.Who,
	whoAll: func(ctx context.Context, to netip.Addr) ([]net.HardwareAddr, error) {
		macs, _, err := netprobe.WhoHas(ctx, to, answerWait)
		return macs, err
	},
	neighbours: netprobe.Neighbours,
}

// Protocol is the network connection type.
type Protocol struct{ wire wire }

func New() *Protocol { return &Protocol{wire: system} }

func (*Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "network", Label: "Network watch", Operations: []string{"read", "subscribe", "browse", "discover", "test"}}
}

func (*Protocol) Validate(it *pb.Item) (string, error) {
	a, err := addressOf(it.GetAddress())
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

func (p *Protocol) Dial(_ context.Context, configJSON string) (drv.Conn, error) {
	cfg, err := parseConfig(configJSON)
	if err != nil {
		return nil, err
	}
	k := &conn{cfg: cfg, wire: p.wire, budget: netprobe.NewBudget(), checks: map[key]*check{}, holders: map[netip.Addr]*holding{}, subs: map[*sub]bool{}, failed: make(chan error, 1), wake: make(chan struct{}, 1)}
	k.budget.SetNever(cfg.Never)
	k.budget.SetRate(cfg.Network, cfg.pace(0))
	if err := k.there(); err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	k.stop = stop
	k.wg.Go(func() { k.run(ctx) })
	k.wg.Go(func() { k.listen(ctx) })
	return k, nil
}

// there is why this computer is not on the network now, or nil. It keeps the ports it read.
func (k *conn) there() error {
	ports, err := k.wire.adapters()
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.ports = ports
	k.mu.Unlock()
	if k.cfg.Routed {
		return nil
	}
	a, on := netprobe.On(ports, k.cfg.Network)
	switch {
	case !on:
		return &drv.Problem{Key: problemNoAddress, Values: map[string]string{"network": k.cfg.Network.String()},
			Err: fmt.Errorf("no network port of this gateway has an address in %s: plug its cable in, give it an address there, or say that the network is behind a router", k.cfg.Network)}
	case !a.On || !a.Cable:
		return &drv.Problem{Key: problemNoCable, Values: map[string]string{"port": a.Name, "network": k.cfg.Network.String()},
			Err: fmt.Errorf("the gateway's own network port %s has no cable, or the other end is off, so nothing is known of %s", a.Name, k.cfg.Network)}
	}
	return nil
}

func (k *conn) Identity(ctx context.Context) (string, error) {
	seen, err := k.seen()
	if err != nil {
		return "", err
	}
	parts := []drv.Words{drv.Say("{network} behind a router", "network", k.cfg.Network)}
	if !k.cfg.Routed {
		k.mu.Lock()
		a, _ := netprobe.On(k.ports, k.cfg.Network)
		k.mu.Unlock()
		parts = []drv.Words{drv.Say("{network} on port {port}", "network", k.cfg.Network, "port", a.Name), drv.Say("devices heard: {count}", "count", len(seen))}
	}
	return drv.Identified(ctx, parts...), nil
}

func (k *conn) Close() error {
	k.stop()
	k.wg.Wait()
	return nil
}

func (k *conn) Failed() <-chan error { return k.failed }

// Device is one heard on the network: `seen` is a JSON list of them, in the order of their addresses.
type Device struct {
	Addr  string `json:"addr"`
	MAC   string `json:"mac"`
	Maker string `json:"maker,omitempty"`
}

// seen are the devices the system remembers on this network, with nothing sent.
func (k *conn) seen() ([]Device, error) {
	all, err := k.wire.neighbours()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b netprobe.Neighbour) int { return a.Addr.Compare(b.Addr) })
	out := []Device{}
	for _, n := range all {
		if k.cfg.Network.Contains(n.Addr) && (len(out) == 0 || out[len(out)-1].Addr != n.Addr.String()) {
			out = append(out, Device{Addr: n.Addr.String(), MAC: n.MAC.String(), Maker: maker.Of(n.MAC)})
		}
	}
	return out, nil
}

// Write: a network watch sets nothing.
func (*conn) Write(_ context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Error: "a network watch is read, not written"}
	}
	return out, nil
}

// Browse lists the devices heard on the network, each with its points.
func (k *conn) Browse(_ context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.Trim(strings.TrimSpace(req.GetFrom()), "/")
	var nodes []*pb.BrowseNode
	if a, ok := device(from); ok {
		for _, p := range []struct {
			a    address
			name string
			w    drv.Words
		}{
			{address{kind: kindOnline, addr: a}, "Online", drv.Say("The device answers")},
			{address{kind: kindTook, addr: a}, "Response time", drv.Say("How long its last answer took")},
			{address{kind: kindHolder, addr: a}, "Hardware address", drv.Say("The hardware address (MAC) of the device; two where two devices use this address")},
		} {
			n := drv.Described(&pb.BrowseNode{Address: p.a.String(), Name: p.name, Readable: true, WireType: p.a.wireType(), Count: 1}, p.w)
			if p.a.kind == kindTook {
				n.Unit = "ms"
			}
			nodes = append(nodes, n)
		}
	} else if from == "" {
		seen, err := k.seen()
		if err != nil {
			return err
		}
		nodes = append(nodes, drv.Described(&pb.BrowseNode{Address: "seen", Name: "Seen", Readable: true, WireType: pb.WireType_STRING, Count: 1}, drv.Say("The devices heard on this network, as a list")))
		for _, d := range seen {
			nodes = append(nodes, &pb.BrowseNode{Address: d.Addr, Name: d.Addr, HasChildren: true, Description: strings.TrimSpace(d.MAC + " " + d.Maker)})
		}
	} else {
		return fmt.Errorf("%q is no device of this network", from)
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 2000
	}
	for _, n := range nodes[:min(limit, len(nodes))] {
		n.Parent = from
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

// Discover: the networks this computer is on, each as the settings that watch it.
func (p *Protocol) Discover(_ context.Context, _ *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	ports, err := p.wire.adapters()
	if err != nil {
		return err
	}
	for _, a := range ports {
		for _, n := range a.Networks {
			// A single address is no network, and one too large is no plant's.
			if n.Bits() > 30 || n.Bits() < 16 {
				continue
			}
			config, _ := json.Marshal(map[string]string{"network": n.Masked().String()})
			d := &pb.DiscoveredDevice{Name: n.Masked().String(), ConfigJson: string(config)}
			if err := send(drv.Found(d, drv.Say("The gateway is {address} there", "address", n.Addr()), drv.Say("network port {port}", "port", a.Name))); err != nil {
				return err
			}
		}
	}
	return nil
}
