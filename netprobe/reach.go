// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

// StepKind is one of the questions Reach asks, in their order.
type StepKind string

const (
	// StepOwn: the address is not this computer's own.
	StepOwn StepKind = "own"
	// StepNetwork: the address is on a network of this computer (Adapter, Network), or a router leads on (Router).
	StepNetwork StepKind = "network"
	// StepCable: that network port has a cable with something at its other end.
	StepCable StepKind = "cable"
	// StepHolder: somebody has the address, and only one device does (MACs).
	StepHolder StepKind = "holder"
	// StepPing: it answers a ping. Many devices are set not to, so this one never ends the search.
	StepPing StepKind = "ping"
	// StepPort: it takes connections on the port.
	StepPort StepKind = "port"
)

// Step is one question's answer. The first that is not Good is why the device is not reached, a ping's apart.
type Step struct {
	Kind    StepKind
	Good    bool
	Adapter Adapter
	Network netip.Prefix
	Router  netip.Addr
	MACs    []net.HardwareAddr
	Ping    Echoed
	Port    Tried
}

// Reach finds out why a device is not reached: from this computer's own cable outwards, one question after the other,
// each said as it is answered, until the first that shows the fault. port 0: no port is tried.
func Reach(ctx context.Context, b *Budget, to netip.Addr, port uint16, wait time.Duration, each func(Step)) error {
	to = to.Unmap()
	ports, err := Adapters()
	if err != nil {
		return err
	}
	if a, mine := own(ports, to); mine {
		each(Step{Kind: StepOwn, Adapter: a})
		return nil
	}
	a, network, near := wire(ports, to)
	if !near {
		for _, x := range ports {
			if x.Router.IsValid() && x.On && x.Cable {
				a = x
				break
			}
		}
	}
	s := Step{Kind: StepNetwork, Good: near || a.Router.IsValid(), Adapter: a, Network: network}
	if !near {
		s.Router = a.Router
	}
	if each(s); !s.Good {
		return nil
	}
	if s = (Step{Kind: StepCable, Good: a.On && a.Cable, Adapter: a}); !s.Good {
		each(s)
		return nil
	}
	each(s)
	turn := func(ask func() error) error {
		done, err := b.Take(ctx, to)
		if err != nil {
			return err
		}
		defer done()
		return ask()
	}
	if near {
		s = Step{Kind: StepHolder, Adapter: a}
		err := turn(func() (err error) { s.MACs, _, err = WhoHas(ctx, to, wait); return })
		// A network port with no hardware addresses (a tunnel) has nobody to ask.
		if err != nil && !errors.Is(err, ErrNotOnWire) {
			return err
		}
		if err == nil {
			s.Good = len(s.MACs) == 1
			if each(s); !s.Good {
				return nil
			}
		}
	}
	s = Step{Kind: StepPing, Adapter: a}
	if err := turn(func() (err error) { s.Ping, err = Echo(ctx, to, 0, wait); return }); err != nil {
		return err
	}
	s.Good = s.Ping.Answer == Replied
	each(s)
	if port == 0 {
		return nil
	}
	s = Step{Kind: StepPort, Adapter: a}
	if err := turn(func() (err error) { s.Port, err = TryPort(ctx, to, port, wait); return }); err != nil {
		return err
	}
	s.Good = s.Port.Answer == Open
	each(s)
	return nil
}
