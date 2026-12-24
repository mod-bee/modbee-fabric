// SPDX-FileCopyrightText: 2026 MR Electrical \& Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const (
	// MTU leaves room for WireGuard on every link met in practice, mobile networks and other tunnels included.
	MTU   = 1280
	nicID = 1
)

// netTun is WireGuard's network adapter as an IP stack inside the program.
type netTun struct {
	ep     *channel.Endpoint
	st     *stack.Stack
	ctx    context.Context
	cancel context.CancelFunc
	events chan tun.Event
	once   sync.Once
	// take is offered each packet that arrives before the stack is; true: it was dealt with.
	take   func(pkt []byte) bool
	rx, tx atomic.Uint64
}

// newNetTun is a stack that answers for `addr`, or, with `every`, for whatever address a packet names.
func newNetTun(addr netip.Addr, every bool) (*netTun, error) {
	st := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	sack := tcpip.TCPSACKEnabled(true)
	st.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)
	ctx, cancel := context.WithCancel(context.Background())
	t := &netTun{ep: channel.New(1024, MTU, ""), st: st, ctx: ctx, cancel: cancel, events: make(chan tun.Event, 1)}
	fail := func(e tcpip.Error) (*netTun, error) {
		cancel()
		st.Close()
		return nil, errors.New(e.String())
	}
	if e := st.CreateNIC(nicID, t.ep); e != nil {
		return fail(e)
	}
	proto := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: netip.PrefixFrom(addr, 32)}
	if e := st.AddProtocolAddress(nicID, proto, stack.AddressProperties{}); e != nil {
		return fail(e)
	}
	if every {
		if e := st.SetPromiscuousMode(nicID, true); e != nil {
			return fail(e)
		}
		if e := st.SetSpoofing(nicID, true); e != nil {
			return fail(e)
		}
	}
	st.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: nicID})
	t.events <- tun.EventUp
	return t, nil
}

func (t *netTun) File() *os.File           { return nil }
func (t *netTun) MTU() (int, error)        { return MTU, nil }
func (t *netTun) Name() (string, error)    { return "modbee-vpn", nil }
func (t *netTun) Events() <-chan tun.Event { return t.events }
func (t *netTun) BatchSize() int           { return 1 }

// Read gives WireGuard the next packet the stack sends.
func (t *netTun) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	pkt := t.ep.ReadContext(t.ctx)
	if pkt == nil {
		return 0, os.ErrClosed
	}
	defer pkt.DecRef()
	view := pkt.ToView()
	defer view.Release()
	n, err := view.Read(bufs[0][offset:])
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	t.tx.Add(uint64(n))
	return 1, nil
}

// Write gives the stack the packets WireGuard received.
func (t *netTun) Write(bufs [][]byte, offset int) (int, error) {
	for i, b := range bufs {
		if t.ctx.Err() != nil {
			return i, os.ErrClosed
		}
		pkt := b[offset:]
		if len(pkt) < header.IPv4MinimumSize || pkt[0]>>4 != 4 {
			continue
		}
		t.rx.Add(uint64(len(pkt)))
		if t.take != nil && t.take(pkt) {
			continue
		}
		p := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pkt)})
		t.ep.InjectInbound(ipv4.ProtocolNumber, p)
		p.DecRef()
	}
	return len(bufs), nil
}

// send puts a whole IP packet on its way to the other end.
func (t *netTun) send(pkt []byte) {
	_ = t.st.WriteRawPacket(nicID, ipv4.ProtocolNumber, buffer.MakeWithData(pkt))
}

func (t *netTun) Close() error {
	t.once.Do(func() {
		t.cancel()
		close(t.events)
		t.st.Close()
		t.ep.Close()
	})
	return nil
}
