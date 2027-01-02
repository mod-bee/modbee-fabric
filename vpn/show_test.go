// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// A machine with two services, of which the session may use one tcp and one udp.
func TestOneMachineIsShownWithTheServicesItIsOfferedWith(t *testing.T) {
	own := OwnNetworks()
	if len(own) == 0 {
		t.Skip("this machine is on no network")
	}
	n := netip.MustParsePrefix(own[0].CIDR)
	var machine string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && n.Contains(p.Addr()) {
			machine = p.Addr().String()
		}
	}
	yes, no := echoServer(t, machine), echoServer(t, machine)
	u, err := net.ListenPacket("udp4", at(machine, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	go func() {
		b := make([]byte, 1500)
		for {
			n, from, err := u.ReadFrom(b)
			if err != nil {
				return
			}
			_, _ = u.WriteTo(b[:n], from)
		}
	}()
	said := uint16(u.LocalAddr().(*net.UDPAddr).Port)
	withAddresses(t, "127.0.0.1/8")
	_, c := pairOf(t, []Network{{CIDR: machine + "/32"}}, nil, []Service{{"tcp", yes, yes}, {"udp", said, said}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	listen := func(to uint16, who Who) string {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go Show(ctx, l, at(machine, to), who, c.Dial)
		return l.Addr().String()
	}
	refused := func(what, address string) {
		t.Helper()
		x, err := net.Dial("tcp4", address)
		if err != nil {
			return
		}
		defer x.Close()
		_ = x.SetDeadline(time.Now().Add(15 * time.Second))
		_, _ = x.Write([]byte("hello"))
		if n, err := x.Read(make([]byte, 9)); err == nil {
			t.Fatalf("%s: %d bytes came back", what, n)
		} else if e, late := err.(net.Error); late && e.Timeout() {
			t.Fatalf("%s: the connection was left open", what)
		}
	}
	x, err := net.Dial("tcp4", listen(yes, nil))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, x, 1<<20)
	refused("a service that is not offered", listen(no, nil))
	refused("somebody it is not shown to", listen(yes, func(a netip.Addr) bool { return a != netip.MustParseAddr("127.0.0.1") }))

	p, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go ShowPackets(ctx, p, at(machine, said), nil, c.Dial)
	// Two senders at a time: each gets its own answers.
	var two [2]net.Conn
	for i := range two {
		if two[i], err = net.Dial("udp4", p.LocalAddr().String()); err != nil {
			t.Fatal(err)
		}
		defer two[i].Close()
		_, _ = two[i].Write([]byte{byte('a' + i)})
	}
	for i, x := range two {
		b := make([]byte, 9)
		_ = x.SetDeadline(time.Now().Add(5 * time.Second))
		if n, err := x.Read(b); err != nil || string(b[:n]) != string(rune('a'+i)) {
			t.Fatalf("sender %d: %q %v", i, b[:n], err)
		}
	}
}

func TestASessionEndsWhenTheServicesItWasOpenedWithChange(t *testing.T) {
	r := newRig(nil)
	r.mu.Lock()
	r.offer.Services = []Service{{"tcp", 102, 102}}
	r.mu.Unlock()
	if a, _ := r.ask(t, "open", anOpen("s1")); !a.OK {
		t.Fatalf("open: %+v", a)
	}
	r.c.Changed()
	if len(r.c.State().Sessions) != 1 {
		t.Fatal("it ended though nothing changed")
	}
	r.mu.Lock()
	r.offer.Services = []Service{{"tcp", 502, 502}}
	r.mu.Unlock()
	r.c.Changed()
	r.until(t, "that it ended", ended("s1", EndStopped))
}
