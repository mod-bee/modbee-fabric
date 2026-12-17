// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipio

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ethernetip/implicit"
)

// freePort is a UDP port nothing holds on the loopback address.
func freePort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// sockDir is a short directory for the local socket (a Unix socket's path is at most 107 bytes).
func sockDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "eipio")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// role is one EtherNet/IP role on the shared port: a connection that consumes consumed and one that produces
// produced to the peer.
type role struct {
	name     string
	consumed uint32
	produced uint32
	ep       *implicit.Endpoint
	conn     *Conn
	got      atomic.Int64
}

func (r *role) open(t *testing.T, p Port, peer netip.AddrPort) {
	t.Helper()
	ua, err := net.ResolveUDPAddr("udp4", p.Addr)
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.open(ua)
	if err != nil {
		t.Fatalf("%s: %v", r.name, err)
	}
	r.conn, r.ep = c, implicit.NewEndpoint(c)
	c.ep.Store(r.ep)
	if _, err := r.ep.Open(implicit.Config{Class: 1, ConsumedID: r.consumed, ConsumeSize: 2,
		OnData: func([]byte, bool, uint64) { r.got.Add(1) }}); err != nil {
		t.Fatal(err)
	}
	out, err := r.ep.Open(implicit.Config{Class: 1, ProducedID: r.produced, Destination: peer, ProduceRPI: 5 * time.Millisecond, ProduceSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := out.SetProduced([]byte{1, 2}, true); err != nil {
		t.Fatal(err)
	}
}

func (r *role) close() { _ = r.ep.Close() }

// peer is a device on the network: it sends to the port and records what reaches it, by connection ID and source port.
type peer struct {
	c    *net.UDPConn
	mu   sync.Mutex
	from map[uint32]map[uint16]int
}

func newPeer(t *testing.T) *peer {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p := &peer{c: c, from: map[uint32]map[uint16]int{}}
	go func() {
		b := make([]byte, 2048)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			m, err := implicit.Decode(b[:n])
			if err != nil {
				continue
			}
			p.mu.Lock()
			if p.from[m.ConnID] == nil {
				p.from[m.ConnID] = map[uint16]int{}
			}
			p.from[m.ConnID][from.Port()]++
			p.mu.Unlock()
		}
	}()
	t.Cleanup(func() { _ = c.Close() })
	return p
}

func (p *peer) addr() netip.AddrPort { return p.c.LocalAddr().(*net.UDPAddr).AddrPort() }

func (p *peer) received(id uint32, port int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.from[id][uint16(port)]
}

func (p *peer) sources(id uint32) []uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var s []uint16
	for port := range p.from[id] {
		s = append(s, port)
	}
	return s
}

func (p *peer) reset() {
	p.mu.Lock()
	p.from = map[uint32]map[uint16]int{}
	p.mu.Unlock()
}

// exchange: each role's datagrams reach it, and the peer receives each role's from the port.
func exchange(t *testing.T, p *peer, port int, roles ...*role) {
	t.Helper()
	p.reset()
	to := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
	start := make([]int64, len(roles))
	for i, r := range roles {
		start[i] = r.got.Load()
	}
	deadline := time.Now().Add(5 * time.Second)
	for seq := uint32(1); ; seq++ {
		done := true
		for i, r := range roles {
			b, _ := implicit.Message{ConnID: r.consumed, EncapSeq: seq, Payload: []byte{byte(seq), byte(seq >> 8), 7, 7}}.Encode()
			_, _ = p.c.WriteToUDPAddrPort(b, to)
			if r.got.Load()-start[i] < 3 || p.received(r.produced, port) < 3 {
				done = false
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			for i, r := range roles {
				t.Errorf("%s: consumed %d datagrams, the peer received %d of its own from port %d (sources %v)", r.name,
					r.got.Load()-start[i], p.received(r.produced, port), port, p.sources(r.produced))
			}
			t.FailNow()
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, r := range roles {
		if s := p.sources(r.produced); len(s) != 1 || int(s[0]) != port {
			t.Errorf("%s: its datagrams came from ports %v, want only %d", r.name, s, port)
		}
	}
}

func newRoles() (*role, *role) {
	return &role{name: "I/O connections", consumed: 0x1001, produced: 0x2001}, &role{name: "server", consumed: 0x1002, produced: 0x2002}
}

// TestBothRolesShareThePort: whichever role opens the port first, both exchange their own datagrams on it.
func TestBothRolesShareThePort(t *testing.T) {
	for _, first := range []int{0, 1} {
		t.Run(fmt.Sprintf("role %d first", first), func(t *testing.T) {
			port, dir, p := freePort(t), sockDir(t), newPeer(t)
			scanner, adapter := newRoles()
			roles := []*role{scanner, adapter}
			pt := Port{Addr: fmt.Sprintf("127.0.0.1:%d", port), Dir: dir, Logf: t.Logf}
			roles[first].open(t, pt, p.addr())
			defer roles[first].close()
			roles[1-first].open(t, pt, p.addr())
			defer roles[1-first].close()
			if roles[first].conn.st.Load().udp == nil || roles[1-first].conn.st.Load().link == nil {
				t.Fatal("the first role does not hold the port, or the second is not served by it")
			}
			exchange(t, p, port, scanner, adapter)
		})
	}
}

// TestEitherRoleRestarts: when the holder ends, the served role takes the port over; the restarted role is served;
// a served role that restarts is served again.
func TestEitherRoleRestarts(t *testing.T) {
	port, dir, p := freePort(t), sockDir(t), newPeer(t)
	a, b := newRoles()
	pt := Port{Addr: fmt.Sprintf("127.0.0.1:%d", port), Dir: dir, Logf: t.Logf}
	a.open(t, pt, p.addr())
	b.open(t, pt, p.addr())
	exchange(t, p, port, a, b)

	a.close()
	exchange(t, p, port, b)
	if b.conn.st.Load().udp == nil {
		t.Fatal("the served role did not take the port over")
	}
	a.open(t, pt, p.addr())
	exchange(t, p, port, a, b)
	if a.conn.st.Load().link == nil {
		t.Fatal("the restarted role is not served")
	}

	a.close()
	a.open(t, pt, p.addr())
	exchange(t, p, port, a, b)
	a.close()
	b.close()
}

// TestPortTakenByAnotherProgram: a port held by a program that serves no role is an error that says so.
func TestPortTakenByAnotherProgram(t *testing.T) {
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	addr := other.LocalAddr().String()
	_, err = Port{Addr: addr, Dir: sockDir(t), Wait: 100 * time.Millisecond}.Listen()
	if err == nil || !strings.Contains(err.Error(), "no other EtherNet/IP role of this gateway serves it") {
		t.Fatalf("Listen on a taken port: %v", err)
	}
}

// TestPortZeroIsOwn: a role on port 0 has a port of its own.
func TestPortZeroIsOwn(t *testing.T) {
	ep, err := Port{Addr: "127.0.0.1:0"}.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if ep.LocalAddr().Port() == 0 {
		t.Fatal("no port")
	}
}

// TestMulticastOnTheHoldersSocket: a served role's groups are joined on the holder's socket, counted with the
// holder's own, left when the role leaves or ends, and joined again by the role when it takes the port over.
func TestMulticastOnTheHoldersSocket(t *testing.T) {
	port, dir, p := freePort(t), sockDir(t), newPeer(t)
	a, b := newRoles()
	pt := Port{Addr: fmt.Sprintf("127.0.0.1:%d", port), Dir: dir, Logf: t.Logf}
	a.open(t, pt, p.addr())
	defer a.close()
	b.open(t, pt, p.addr())
	g := group{netip.MustParseAddr("239.192.40.1"), netip.IPv4Unspecified()}
	if err := a.conn.JoinGroup(g.addr, g.ifaddr); err != nil {
		t.Skipf("multicast not available here: %v", err)
	}
	joined := func(c *Conn) int {
		c.opMu.Lock()
		defer c.opMu.Unlock()
		return c.groups[g]
	}
	if err := b.conn.JoinGroup(g.addr, g.ifaddr); err != nil {
		t.Fatal(err)
	}
	if joined(a.conn) != 2 {
		t.Fatalf("the holder counts %d joins, want 2", joined(a.conn))
	}
	if err := b.conn.LeaveGroup(g.addr, g.ifaddr); err != nil {
		t.Fatal(err)
	}
	if joined(a.conn) != 1 {
		t.Fatalf("the holder counts %d joins after the served role left, want 1", joined(a.conn))
	}
	if err := b.conn.JoinGroup(g.addr, g.ifaddr); err != nil {
		t.Fatal(err)
	}
	if err := b.conn.SetMulticastInterface(netip.MustParseAddr("127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	b.close()
	waitFor(t, "the ended role's join left", func() bool { return joined(a.conn) == 1 })

	b.open(t, pt, p.addr())
	if err := b.conn.JoinGroup(g.addr, g.ifaddr); err != nil {
		t.Fatal(err)
	}
	a.close()
	waitFor(t, "the served role holding the port with its group", func() bool {
		return b.conn.st.Load().udp != nil && joined(b.conn) == 1
	})
	b.close()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestFrames: what the local socket carries reads back as written, and a malformed frame is refused.
func TestFrames(t *testing.T) {
	from := netip.MustParseAddrPort("192.168.1.20:2222")
	f := frame(opData, from, []byte{1, 2, 3})
	op, body, err := readFrame(strings.NewReader(string(f)), make([]byte, maxFrame))
	if err != nil || op != opData {
		t.Fatalf("readFrame: %c %v", op, err)
	}
	if a, b, err := datagramOf(body); err != nil || a != from || string(b) != "\x01\x02\x03" {
		t.Fatalf("datagramOf: %v % x %v", a, b, err)
	}
	g := group{netip.MustParseAddr("239.1.2.3"), netip.MustParseAddr("10.0.0.5")}
	_, body, _ = readFrame(strings.NewReader(string(requestFrame(opJoin, 7, g))), make([]byte, maxFrame))
	if id, got, err := requestOf(body); err != nil || id != 7 || got != g {
		t.Fatalf("requestOf: %d %v %v", id, got, err)
	}
	if _, _, err := datagramOf([]byte{1, 2}); err == nil {
		t.Error("a short datagram frame was taken")
	}
	if _, _, err := requestOf([]byte{1}); err == nil {
		t.Error("a short request frame was taken")
	}
	if _, _, err := readFrame(strings.NewReader("\xff\xff\xff\xff"), make([]byte, maxFrame)); err == nil {
		t.Error("an oversized frame was taken")
	}
}
