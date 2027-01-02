// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"runtime"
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
	return pairOf(t, nets, ports, nil)
}

func pairOf(t *testing.T, nets []Network, ports []Port, services []Service) (*Site, *Client) {
	t.Helper()
	a, b := joined(t)
	sk, _ := NewKey()
	ck, _ := NewKey()
	s, err := NewSite(SiteConfig{Key: sk, PeerKey: ck.Public(), Server: a, Address: siteAddr, PeerAddress: personAddr, Networks: nets, Ports: ports, Services: services, Logf: t.Logf})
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
	if _, ok := s.target("tcp", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), open)); ok {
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
	// This computer stands for another machine on the network: the device does not know the address as its own.
	withAddresses(t, "127.0.0.1/8")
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

// withAddresses gives the computer addresses of the test's own.
func withAddresses(t *testing.T, cidrs ...string) {
	t.Helper()
	was := interfaceAddrs
	t.Cleanup(func() { interfaceAddrs = was })
	interfaceAddrs = func() ([]net.Addr, error) {
		var out []net.Addr
		for _, c := range cidrs {
			ip, n, err := net.ParseCIDR(c)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, &net.IPNet{IP: ip, Mask: n.Mask})
		}
		return out, nil
	}
}

func TestTheDeviceIsReachedAtItsOfferedPortsOnlyByAnyOfItsAddresses(t *testing.T) {
	withAddresses(t, "127.0.0.1/8", "192.168.1.5/24", "10.0.0.2/31")
	s := &Site{addr: siteAddr, ports: map[uint16]bool{5020: true}, nets: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("10.0.0.2/31")}}
	for to, want := range map[string]bool{
		"100.64.7.1:5020": true, "100.64.7.1:22": false,
		"192.168.1.5:5020": true, "192.168.1.5:22": false, "10.0.0.2:22": false,
		"192.168.1.6:22": true, "10.0.0.3:22": true, "192.168.7.255:22": true,
		"192.168.1.255:47808": false, "192.168.1.0:47808": false, "172.16.0.1:22": false,
	} {
		if _, ok := s.target("tcp", netip.MustParseAddrPort(to)); ok != want {
			t.Errorf("%s is let through: %v", to, ok)
		}
	}
	if to, _ := s.target("tcp", netip.MustParseAddrPort("192.168.1.5:5020")); to != "127.0.0.1:5020" {
		t.Errorf("by its own network the device is reached at %s, where it does not know the session", to)
	}
	interfaceAddrs = func() ([]net.Addr, error) { return nil, net.ErrClosed }
	if _, ok := s.target("tcp", netip.MustParseAddrPort("192.168.1.6:22")); ok {
		t.Error("the device does not know its own addresses, and lets everything through")
	}
}

func TestASessionOpensNoMoreConnectionsThanItMay(t *testing.T) {
	port := echoServer(t, "127.0.0.1")
	s, c := pair(t, nil, []Port{{Port: port, Name: "echo"}})
	s.open.Store(tcpAtOnce - 1)
	to := net.JoinHostPort(siteAddr.String(), strconv.Itoa(int(port)))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first, err := c.Dial(ctx, "tcp", to)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := c.Dial(ctx, "tcp", to); err == nil {
		second.Close()
		t.Fatal("one more connection than a session may open")
	}
	first.Close()
	for end := time.Now().Add(5 * time.Second); s.open.Load() != tcpAtOnce-1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the connection's place is not free again: %d", s.open.Load())
		}
	}
	if third, err := c.Dial(ctx, "tcp", to); err != nil {
		t.Fatalf("a freed place: %v", err)
	} else {
		third.Close()
	}
}

func TestAConnectionOneEndFinishedWithDoesNotKeepItsPlace(t *testing.T) {
	was := halfIdle
	halfIdle = 300 * time.Millisecond
	defer func() { halfIdle = was }()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	machine := make(chan net.Conn, 1)
	go func() {
		if in, err := l.Accept(); err == nil {
			machine <- in
		}
	}()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	s, c := pair(t, nil, []Port{{Port: port, Name: "slow"}})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	in, err := c.Dial(ctx, "tcp", net.JoinHostPort(siteAddr.String(), strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	m := <-machine
	defer m.Close()
	time.Sleep(2 * halfIdle)
	if s.open.Load() != 1 {
		t.Fatal("a quiet connection that nobody finished with was closed")
	}
	if err := in.(halfCloser).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// What the machine still sends arrives, for longer than the quiet time.
	b := make([]byte, 1)
	for range 5 {
		time.Sleep(halfIdle / 2)
		if _, err := m.Write([]byte{7}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(in, b); err != nil {
			t.Fatalf("the machine's answer was cut: %v", err)
		}
	}
	for end := time.Now().Add(5 * time.Second); s.open.Load() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a machine that never closes its side keeps the connection's place")
		}
	}
}

func TestADeviceCanTellSessionsApartByWhereTheyComeFrom(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS has 127.0.0.1 only")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	from := make(chan string, 1)
	go func() {
		if in, err := l.Accept(); err == nil {
			h, _, _ := net.SplitHostPort(in.RemoteAddr().String())
			from <- h
			in.Close()
		}
	}()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	_, c := pair(t, nil, []Port{{Port: port, Name: "web"}})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	in, err := c.Dial(ctx, "tcp", net.JoinHostPort(siteAddr.String(), strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if got := <-from; got != "127.64.7.2" || got != LocalSource(personAddr).String() {
		t.Errorf("it came from %s", got)
	}
}
