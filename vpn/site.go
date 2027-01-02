// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// knockAfter is how long an end hears nothing before it makes a new handshake: longer than the other end's keepalive.
var knockAfter = 40 * time.Second

const (
	// keepaliveSeconds keeps the way back open through the routers and mobile networks between an end and the server.
	keepaliveSeconds = 25
	// freshHandshake is how long after a handshake the other end counts as there: WireGuard makes a new one every two
	// minutes while anything is sent, the keepalives included.
	freshHandshake = 150 * time.Second
	dialTimeout    = 10 * time.Second
	udpIdle        = 2 * time.Minute
	// tcpAtOnce and udpAtOnce bound what one session opens on the device's networks.
	tcpAtOnce = 512
	udpAtOnce = 512
	flowBytes = 64 << 10
)

// halfIdle is how long a connection stays that one end has finished with while the other sends nothing: a machine that
// never closes its side would keep the connection's place.
var halfIdle = 2 * time.Minute

// SiteConfig is one session at the device.
type SiteConfig struct {
	Key     Key
	PeerKey Key
	// Server is where both ends send, host:port.
	Server string
	// Address is the device's own address in the tunnel, PeerAddress the person's.
	Address, PeerAddress netip.Addr
	Networks             []Network
	Ports                []Port
	// Services are what may be used of the machines on Networks; nil: everything, a ping included.
	Services []Service
	Logf     func(string, ...any)
}

// Site is a session at the device: open from NewSite until Close.
type Site struct {
	addr netip.Addr
	// from is the address the session's connections to the device itself come from (not valid: any).
	from  netip.Addr
	nets  []netip.Prefix
	ports map[uint16]bool
	// services of the machines on nets; nil: every one.
	services []Service
	net      *netTun
	dev      *device.Device
	ctx      context.Context
	cancel   context.CancelFunc
	logf     func(string, ...any)
	pings    chan struct{}
	udps     atomic.Int64
	open     atomic.Int64
}

// NewSite opens a session at the device.
func NewSite(c SiteConfig) (*Site, error) {
	nets, err := parseNetworks(c.Networks)
	if err != nil {
		return nil, err
	}
	s := &Site{addr: c.Address, from: LocalSource(c.PeerAddress), nets: nets, services: c.Services, ports: map[uint16]bool{}, logf: c.Logf, pings: make(chan struct{}, pingsAtOnce)}
	if s.logf == nil {
		s.logf = func(string, ...any) {}
	}
	for _, p := range c.Ports {
		s.ports[p.Port] = true
	}
	nt, err := newNetTun(c.Address, true)
	if err != nil {
		return nil, err
	}
	s.net = nt
	s.ctx, s.cancel = context.WithCancel(context.Background())
	nt.take = s.ping
	nt.st.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(nt.st, 0, tcpAtOnce, func(r *tcp.ForwarderRequest) { go s.tcp(r) }).HandlePacket)
	nt.st.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(nt.st, s.udp).HandlePacket)
	if s.dev, err = startWireGuard(nt, c.Key, c.PeerKey, c.Server, []netip.Prefix{netip.PrefixFrom(c.PeerAddress, 32)}, s.logf); err != nil {
		s.cancel()
		return nil, err
	}
	return s, nil
}

// startWireGuard runs WireGuard on an adapter with its one peer: the session's other end, reached through the server.
func startWireGuard(t tun.Device, key, peer Key, server string, allowed []netip.Prefix, logf func(string, ...any)) (*device.Device, error) {
	at, err := resolve(server)
	if err != nil {
		_ = t.Close()
		return nil, err
	}
	d := device.NewDevice(t, conn.NewDefaultBind(), &device.Logger{Verbosef: device.DiscardLogf, Errorf: func(f string, a ...any) { logf("WireGuard: "+f, a...) }})
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\nreplace_peers=true\npublic_key=%s\nendpoint=%s\npersistent_keepalive_interval=%d\nreplace_allowed_ips=true\n", key.hex(), peer.hex(), at, keepaliveSeconds)
	for _, p := range allowed {
		fmt.Fprintf(&b, "allowed_ip=%s\n", p)
	}
	if err := d.IpcSet(b.String()); err != nil {
		d.Close()
		return nil, err
	}
	if err := d.Up(); err != nil {
		d.Close()
		return nil, err
	}
	go knock(d, peer, knockAfter)
	return d, nil
}

// knock makes a new handshake while the other end is silent. A server that restarted knows where an end is by its next
// handshake, and an end with nothing to send but keepalives makes none for minutes.
func knock(d *device.Device, peer Key, after time.Duration) {
	tick := time.NewTicker(after / 8)
	defer tick.Stop()
	var received uint64
	heard := time.Now()
	for {
		select {
		case <-d.Wait():
			return
		case <-tick.C:
		}
		l := linkOf(d)
		if l.Received != received || l.LastHandshake.IsZero() {
			received, heard = l.Received, time.Now()
			continue
		}
		if time.Since(heard) < after {
			continue
		}
		heard = time.Now()
		if p := d.LookupPeer(device.NoisePublicKey(peer)); p != nil {
			_ = p.SendHandshakeInitiation(false)
		}
	}
}

func resolve(server string) (netip.AddrPort, error) {
	a, err := net.ResolveUDPAddr("udp", server)
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return netip.AddrPort{}, fmt.Errorf("the VPN server's name %q is not known on this network", dns.Name)
		}
		return netip.AddrPort{}, fmt.Errorf("%q is not a VPN server's address: %w", server, err)
	}
	ap := a.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), nil
}

func (s *Site) reaches(a netip.Addr) bool {
	if refused(a) {
		return false
	}
	for _, n := range s.nets {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

// target is where a connection to an address and port of the tunnel goes, or false: not let through. The device itself
// is reached at its offered ports only, and the same way by whichever of its addresses, so that its programs know the
// session (LocalSource), a machine on its networks with its offered services only; a network's own and broadcast addresses are nobody's.
func (s *Site) target(protocol string, a netip.AddrPort) (string, bool) {
	device := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(a.Port())))
	if a.Addr() == s.addr {
		return device, s.ports[a.Port()]
	}
	if !s.reaches(a.Addr()) {
		return "", false
	}
	own, broadcast, err := ownAddress(a.Addr())
	if err != nil || broadcast {
		return "", false
	}
	if own {
		return device, s.ports[a.Port()]
	}
	return a.String(), serves(s.services, protocol, a.Port())
}

// LocalSource is the address a session's connections to the device itself come from, one for each person's address in
// the tunnel, so that a program on the device can tell the sessions apart. Not every system has these addresses: there
// they come from 127.0.0.1.
func LocalSource(person netip.Addr) netip.Addr {
	if !person.Is4() || !tunnel.Contains(person) {
		return netip.Addr{}
	}
	b := person.As4()
	return netip.AddrFrom4([4]byte{127, b[1], b[2], b[3]})
}

// dial connects to what target gave.
func (s *Site) dial(ctx context.Context, network, to string) (net.Conn, error) {
	if ap, err := netip.ParseAddrPort(to); err == nil && ap.Addr().IsLoopback() && s.from.IsValid() {
		var local net.Addr = &net.TCPAddr{IP: s.from.AsSlice()}
		if network == "udp4" {
			local = &net.UDPAddr{IP: s.from.AsSlice()}
		}
		out, err := (&net.Dialer{LocalAddr: local}).DialContext(ctx, network, to)
		if err == nil || !errors.Is(err, syscall.EADDRNOTAVAIL) {
			return out, err
		}
	}
	return (&net.Dialer{}).DialContext(ctx, network, to)
}

// slot takes one of `most` places, or says there is none.
func slot(n *atomic.Int64, most int64) bool {
	if n.Add(1) <= most {
		return true
	}
	n.Add(-1)
	return false
}

// tcp joins a connection to the machine it is for. The machine is connected first: one that refuses is refused at the
// person's end too, and one that does not answer looks as it would on site.
func (s *Site) tcp(r *tcp.ForwarderRequest) {
	to, ok := s.target("tcp", r.ID().Local)
	if !ok || !slot(&s.open, tcpAtOnce) {
		r.Complete(true)
		return
	}
	defer s.open.Add(-1)
	ctx, cancel := context.WithTimeout(s.ctx, dialTimeout)
	defer cancel()
	out, err := s.dial(ctx, "tcp4", to)
	if err != nil {
		r.Complete(connRefused(err))
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		out.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)
	splice(s.ctx, gonet.NewTCPConn(&wq, ep), out)
}

type halfCloser interface{ CloseWrite() error }

// lastWay reads one end of a connection: once the other way has ended, for as long as something still comes.
type lastWay struct {
	net.Conn
	half *atomic.Bool
}

func (r lastWay) Read(p []byte) (int, error) {
	if r.half.Load() {
		_ = r.Conn.SetReadDeadline(time.Now().Add(halfIdle))
	}
	return r.Conn.Read(p)
}

// splice carries bytes both ways until both ways have ended; one end closing its way closes it at the other, and the
// way that is left ends when nothing comes for a while.
func splice(ctx context.Context, a, b net.Conn) {
	stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
	defer stop()
	var wg sync.WaitGroup
	var half atomic.Bool
	one := func(dst, src net.Conn) {
		defer wg.Done()
		_, err := io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{lastWay{src, &half}}, make([]byte, flowBytes))
		if h, ok := dst.(halfCloser); ok && err == nil {
			half.Store(true)
			_ = dst.SetReadDeadline(time.Now().Add(halfIdle)) // the other way may wait for its next byte already
			_ = h.CloseWrite()
			return
		}
		a.Close()
		b.Close()
	}
	wg.Add(2)
	go one(a, b)
	go one(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

// udp joins a flow of datagrams to the machine it is for, until neither side has sent for a while.
func (s *Site) udp(r *udp.ForwarderRequest) bool {
	to, ok := s.target("udp", r.ID().Local)
	if !ok || !slot(&s.udps, udpAtOnce) {
		return true
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		s.udps.Add(-1)
		return true
	}
	in := gonet.NewUDPConn(&wq, ep)
	out, err := s.dial(s.ctx, "udp4", to)
	if err != nil {
		s.udps.Add(-1)
		in.Close()
		return true
	}
	go func() {
		defer s.udps.Add(-1)
		relayDatagrams(s.ctx, in, out)
	}()
	return true
}

func relayDatagrams(ctx context.Context, a, b net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
	defer stop()
	defer cancel()
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	one := func(dst, src net.Conn) {
		defer cancel()
		buf := make([]byte, 65536)
		for {
			_ = src.SetReadDeadline(time.Now().Add(udpIdle))
			n, err := src.Read(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() && time.Since(time.Unix(0, last.Load())) < udpIdle {
					continue
				}
				// A machine that says nothing listens there: the flow stays, as the sender may try again.
				if connRefused(err) {
					continue
				}
				return
			}
			last.Store(time.Now().UnixNano())
			if _, err := dst.Write(buf[:n]); err != nil && !connRefused(err) {
				return
			}
		}
	}
	done := make(chan struct{})
	go func() { one(a, b); close(done) }()
	one(b, a)
	<-done
}

// Link is how a session's tunnel is doing.
type Link struct {
	// Up: the other end answered lately.
	Up bool
	// LastHandshake is when the two ends last agreed on keys (zero: not yet).
	LastHandshake time.Time
	// Received and Sent count what crossed the network, WireGuard's own messages included.
	Received, Sent uint64
}

func linkOf(d *device.Device) Link {
	var l Link
	text, err := d.IpcGet()
	if err != nil {
		return l
	}
	var sec int64
	for _, line := range strings.Split(text, "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(v, 10, 64)
		case "rx_bytes":
			l.Received, _ = strconv.ParseUint(v, 10, 64)
		case "tx_bytes":
			l.Sent, _ = strconv.ParseUint(v, 10, 64)
		}
	}
	if sec > 0 {
		l.LastHandshake = time.Unix(sec, 0)
		l.Up = time.Since(l.LastHandshake) < freshHandshake
	}
	return l
}

// Link is how the tunnel is doing now.
func (s *Site) Link() Link { return linkOf(s.dev) }

// Connections is how many connections the session holds open on the device's networks.
func (s *Site) Connections() int { return int(s.open.Load() + s.udps.Load()) }

// Close ends the session and every connection made in it.
func (s *Site) Close() {
	s.cancel()
	s.dev.Close()
}
