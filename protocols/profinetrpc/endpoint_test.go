// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinetrpc

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/l2"
	"github.com/otfabric/go-profinet/netstack"
	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/rpc"
	"github.com/otfabric/go-profinet/vnet"
)

type host struct {
	mux   *l2.Mux
	stack *netstack.Stack
}

func newHost(t *testing.T, n *vnet.Network, last byte, ip string) host {
	t.Helper()
	ep, err := n.NewEndpoint(vnet.EndpointConfig{MAC: ethernet.MAC{0x02, 0, 0, 0, 0, last}})
	if err != nil {
		t.Fatal(err)
	}
	mux := l2.NewMux(ep)
	st, err := netstack.New(mux, netstack.Config{Addr: netip.MustParseAddr(ip), Mask: mask})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close(); _ = mux.Close(); _ = ep.Close() })
	return host{mux: mux, stack: st}
}

var mask = netip.MustParseAddr("255.255.255.0")

func request(iface rpc.UUID, seq uint32) []byte {
	h := rpc.Header{Type: rpc.TypeRequest, DRep: [3]byte{0x10}, Iface: iface, Activity: rpc.NewRandomUUID(), SeqNum: seq, IfaceVersion: 1}
	return h.AppendTo(nil)
}

// read returns the sequence numbers of the requests a socket reads within the wait.
func read(c net.PacketConn, wait time.Duration) []uint32 {
	var got []uint32
	b := make([]byte, 2048)
	for {
		_ = c.SetReadDeadline(time.Now().Add(wait))
		n, _, err := c.ReadFrom(b)
		if err != nil {
			return got
		}
		h, _, err := rpc.DecodeHeader(b[:n])
		if err != nil {
			got = append(got, 0)
			continue
		}
		got = append(got, h.SeqNum)
	}
}

// Both roles of one host on the RPC port: the first opens it on the IP stack, the second serves it from the frames;
// each reads only its own requests, and once the first has gone the second holds the IP stack's port.
func TestTwoRolesShareTheRPCPort(t *testing.T) {
	network := vnet.New(1)
	defer network.Close()
	gw := newHost(t, network, 1, "192.168.0.1")
	plc := newHost(t, network, 2, "192.168.0.2")
	ctx := context.Background()
	addr := ":" + "34964"
	endpoint := func(r Role) *Endpoint {
		return &Endpoint{Mux: gw.mux, Addr: netip.MustParseAddr("192.168.0.1"), Mask: mask, Listen: gw.stack.ListenPacket, Role: r, Logf: t.Logf, Retry: 20 * time.Millisecond}
	}
	ctrl, err := endpoint(Controller).ListenPacket(ctx, "udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := endpoint(Device).ListenPacket(ctx, "udp4", addr)
	if err != nil {
		t.Fatalf("the second role on the port: %v", err)
	}
	defer dev.Close()
	if dev.(*roleConn).stop == nil {
		t.Fatal("the second role did not serve the port from the frames")
	}
	client, err := plc.stack.ListenPacket(ctx, "udp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	to := &net.UDPAddr{IP: net.IPv4(192, 168, 0, 1), Port: rpc.Port}
	for i, iface := range []rpc.UUID{pnio.ControllerInterface, pnio.DeviceInterface, pnio.ControllerInterface, rpc.MustParseUUID("e1af8308-5d1f-11c9-91a4-08002b14a0fa")} {
		if _, err := client.WriteTo(request(iface, uint32(i+1)), to); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.WriteTo([]byte("not RPC"), to); err != nil {
		t.Fatal(err)
	}
	if got := read(ctrl, 200*time.Millisecond); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("the IO controller read %v, want its requests 1 and 3", got)
	}
	if got := read(dev, 200*time.Millisecond); len(got) != 3 || got[0] != 2 || got[1] != 4 || got[2] != 0 {
		t.Fatalf("the IO device read %v, want requests 2 and 4 and the datagram that is not RPC", got)
	}

	// The answer leaves from the RPC port, whichever stack carries it.
	if _, err := dev.WriteTo(request(pnio.DeviceInterface, 9), client.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2048)
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, from, err := client.ReadFrom(b); err != nil || from.(*net.UDPAddr).Port != rpc.Port {
		t.Fatalf("the device's answer: from %v, %v", from, err)
	}

	_ = ctrl.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := gw.stack.ListenPacket(ctx, "udp4", addr)
		if err != nil {
			break // held by the device role
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the IO device never held the IP stack's port once the IO controller had gone")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := client.WriteTo(request(pnio.DeviceInterface, 5), to); err != nil {
		t.Fatal(err)
	}
	if got := read(dev, 200*time.Millisecond); len(got) != 1 || got[0] != 5 {
		t.Fatalf("the IO device read %v after the IO controller had gone, want 5", got)
	}
	_ = dev.Close()
	if c, err := gw.stack.ListenPacket(ctx, "udp4", addr); err != nil {
		t.Fatalf("the port stayed held after the IO device closed: %v", err)
	} else {
		_ = c.Close()
	}
}

// Any other port is the IP stack's, as asked.
func TestOtherPortsAreTheStacks(t *testing.T) {
	network := vnet.New(1)
	defer network.Close()
	gw := newHost(t, network, 1, "192.168.0.1")
	e := &Endpoint{Mux: gw.mux, Addr: netip.MustParseAddr("192.168.0.1"), Mask: mask, Listen: gw.stack.ListenPacket, Role: Device}
	c, err := e.ListenPacket(context.Background(), "udp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*roleConn); ok {
		t.Fatal("a client socket reads only RPC requests")
	}
}
