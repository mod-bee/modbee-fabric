// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"
)

// joined is a server for one session: two sockets, what comes in on one going out of the other to whoever last sent there.
func joined(t *testing.T) (a, b string) {
	t.Helper()
	var s [2]*net.UDPConn
	for i := range s {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		s[i] = c
	}
	var mu sync.Mutex
	var at [2]*net.UDPAddr
	for i := range s {
		go func() {
			buf := make([]byte, 65536)
			for {
				n, from, err := s[i].ReadFromUDP(buf)
				if err != nil {
					return
				}
				mu.Lock()
				at[i] = from
				to := at[1-i]
				mu.Unlock()
				if to != nil {
					_, _ = s[1-i].WriteToUDP(buf[:n], to)
				}
			}
		}()
	}
	return s[0].LocalAddr().String(), s[1].LocalAddr().String()
}

func echoServer(t *testing.T, addr string) uint16 {
	t.Helper()
	l, err := net.Listen("tcp4", net.JoinHostPort(addr, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c); _ = c.(*net.TCPConn).CloseWrite() }()
		}
	}()
	return uint16(l.Addr().(*net.TCPAddr).Port)
}

var siteAddr, personAddr = netip.MustParseAddr("100.64.7.1"), netip.MustParseAddr("100.64.7.2")

func pair(t *testing.T, nets []Network, ports []Port) (*Site, *Client) {
	t.Helper()
	a, b := joined(t)
	sk, _ := NewKey()
	ck, _ := NewKey()
	s, err := NewSite(SiteConfig{Key: sk, PeerKey: ck.Public(), Server: a, Address: siteAddr, PeerAddress: personAddr, Networks: nets, Ports: ports, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c, err := NewClient(ClientConfig{Key: ck, PeerKey: sk.Public(), Server: b, Address: personAddr, PeerAddress: siteAddr, Networks: nets, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return s, c
}

func roundTrip(t *testing.T, c net.Conn, size int) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	want := bytes.Repeat([]byte("ModBee 0123456789"), size/17+1)[:size]
	go func() { _, _ = c.Write(want); _ = c.(interface{ CloseWrite() error }).CloseWrite() }()
	got, err := io.ReadAll(c)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes of %d back, err %v", len(got), len(want), err)
	}
}

func at(a string, port uint16) string { return net.JoinHostPort(a, strconv.Itoa(int(port))) }

func TestASessionReachesTheDevicesOwnPortsAndNothingElseOnIt(t *testing.T) {
	open, shut := echoServer(t, "127.0.0.1"), echoServer(t, "127.0.0.1")
	s, c := pair(t, nil, []Port{{Port: open, Name: "Test"}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := c.Dial(ctx, "tcp", at(siteAddr.String(), open))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, 3<<20)
	if l := s.Link(); !l.Up || l.Received < 3<<20 {
		t.Fatalf("the link does not say it is up and what it carried: %+v", l)
	}
	if _, err := c.Dial(ctx, "tcp", at(siteAddr.String(), shut)); err == nil {
		t.Fatal("a port of the device that is not offered was reached")
	}
	if _, ok := s.target(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), open)); ok {
		t.Fatal("the device's loopback is reached by its own address")
	}
}

func TestASessionReachesMachinesOnTheDevicesNetworks(t *testing.T) {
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
	port := echoServer(t, machine)
	s, c := pair(t, own[:1], nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	l, err := c.Forward(0, at(machine, port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conn, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn, 1<<20)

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
	uc, err := c.Dial(ctx, "udp", u.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc.Write([]byte("who is there"))
	b := make([]byte, 100)
	if n, err := uc.Read(b); err != nil || string(b[:n]) != "who is there" {
		t.Fatalf("udp: %q %v", b[:n], err)
	}
	if _, err := c.Dial(ctx, "tcp", at(machine, 1)); err == nil {
		t.Fatal("a port nothing listens on was connected")
	}
	if !echo(ctx, netip.MustParseAddr(machine), []byte("abcdefgh")) {
		t.Fatal("a machine that is there does not answer a ping")
	}
	s.Close()
	if s.Connections() < 0 {
		t.Fatal("connections counted below none")
	}
}

func TestNetworksAPersonMayNotReach(t *testing.T) {
	s := &Site{nets: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}
	for _, a := range []string{"127.0.0.1", "169.254.169.254", "224.0.0.1", "255.255.255.255", "0.0.0.0"} {
		if s.reaches(netip.MustParseAddr(a)) {
			t.Errorf("%s is reached", a)
		}
	}
	if !s.reaches(netip.MustParseAddr("192.168.1.10")) {
		t.Error("a machine on an allowed network is not reached")
	}
	allowed := []Network{{CIDR: "192.168.1.0/24", Name: "eth0"}}
	if got, err := narrow(allowed, []string{"192.168.1.10"}); err != nil || got[0].CIDR != "192.168.1.10/32" {
		t.Errorf("one machine of a network: %v %v", got, err)
	}
	for _, a := range []string{"192.168.2.0/24", "192.168.0.0/16", "rubbish"} {
		if _, err := narrow(allowed, []string{a}); err == nil {
			t.Errorf("%s was allowed", a)
		}
	}
}

// A server that restarts knows neither end any more: data belongs to nobody until each end has made a handshake.
func TestAnIdleEndIsFoundAgainByAServerThatRestarted(t *testing.T) {
	was := knockAfter
	knockAfter = 2 * time.Second
	t.Cleanup(func() { knockAfter = was })
	var s [2]*net.UDPConn
	var mu sync.Mutex
	var at [2]*net.UDPAddr
	for i := range s {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		s[i] = c
	}
	for i := range s {
		go func() {
			buf := make([]byte, 65536)
			for {
				n, from, err := s[i].ReadFromUDP(buf)
				if err != nil {
					return
				}
				mu.Lock()
				if buf[0] == 1 || buf[0] == 2 {
					at[i] = from
				}
				known, to := at[i] != nil, at[1-i]
				mu.Unlock()
				if known && to != nil {
					_, _ = s[1-i].WriteToUDP(buf[:n], to)
				}
			}
		}()
	}
	sk, _ := NewKey()
	ck, _ := NewKey()
	site, err := NewSite(SiteConfig{Key: sk, PeerKey: ck.Public(), Server: s[0].LocalAddr().String(), Address: siteAddr, PeerAddress: personAddr, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(site.Close)
	person, err := NewClient(ClientConfig{Key: ck, PeerKey: sk.Public(), Server: s[1].LocalAddr().String(), Address: personAddr, PeerAddress: siteAddr, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(person.Close)
	both := func(what string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			mu.Lock()
			found := at[0] != nil && at[1] != nil
			mu.Unlock()
			if found && site.Link().Up && person.Link().Up {
				return
			}
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	both("the ends did not meet")
	mu.Lock()
	at = [2]*net.UDPAddr{}
	mu.Unlock()
	both("the server did not find both ends again")
}
