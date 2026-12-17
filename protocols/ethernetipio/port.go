// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ethernetipio is the EtherNet/IP I/O port (UDP 2222) the gateway's two EtherNet/IP roles share: the I/O
// connections (the driver host) and the EtherNet/IP server (a process of its own) both receive their I/O on it, and the
// IP stack gives a port to one socket. The role that opens it first holds it and serves the other on a local socket of
// the install's (Port.Dir): each datagram goes to the role whose connection consumes its connection ID, the other
// role sends from the port through the holder, and its multicast groups are joined on the holder's socket. When the
// holder ends, the served role takes the port over; a role that starts later is served. A device that is scanner and
// adapter at once does the same on its one socket.
package ethernetipio

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/ipc"
	"github.com/otfabric/go-ethernetip/implicit"
	"golang.org/x/net/ipv4"
)

// Port is a role's I/O port.
type Port struct {
	// Addr is the UDP address of the role's I/O, ":2222". A role on port 0 has a port of its own, shared with no one.
	Addr string
	// Dir is where the holder of the port serves the other roles: the gateway's data directory, which every process
	// of the install shares ("": DefaultDir()).
	Dir string
	// Logf logs who holds the port (nil: nothing).
	Logf func(string, ...any)
	// Wait is how long Listen waits for the holder of a taken port to serve it (zero: 3 s).
	Wait time.Duration
}

// DefaultDir is the gateway's data directory (MODBEE_GW_DATA), or modbee-gateway in the temporary directory for a
// process that runs outside an install.
func DefaultDir() string {
	if d := os.Getenv("MODBEE_GW_DATA"); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "modbee-gateway")
}

// Listen opens the role's I/O endpoint on the port: the endpoint's socket is a Conn.
func (p Port) Listen(opts ...implicit.EndpointOption) (*implicit.Endpoint, error) {
	ua, err := net.ResolveUDPAddr("udp4", p.Addr)
	if err != nil {
		return nil, fmt.Errorf("the I/O address %q: %w", p.Addr, err)
	}
	if ua.Port == 0 {
		return implicit.Listen(p.Addr, opts...)
	}
	if ua.IP == nil {
		ua.IP = net.IPv4zero
	}
	c, err := p.open(ua)
	if err != nil {
		return nil, err
	}
	ep := implicit.NewEndpoint(c, opts...)
	c.ep.Store(ep)
	return ep, nil
}

// Conn is a role's socket on the I/O port: the port itself while the role holds it, else the holder's service.
type Conn struct {
	laddr *net.UDPAddr
	sock  string
	logf  func(string, ...any)
	// ep is the role's endpoint: the datagrams its connections consume are the holder's own.
	ep atomic.Pointer[implicit.Endpoint]
	// st is the current mode; mu orders its changes, opMu the multicast operations and the changes of holder.
	st   atomic.Pointer[mode]
	mu   sync.Mutex
	opMu sync.Mutex
	done chan struct{}
	wg   sync.WaitGroup

	// While the role holds the port: the local socket, the roles it serves, and the memberships of every role on the
	// port's socket, counted (under opMu).
	ln     net.Listener
	guests map[*guest]struct{}
	groups map[group]int
	// The role's own memberships and multicast interface, set on each new holder (under opMu).
	own  map[group]int
	mcIf netip.Addr
}

// mode is how a role reaches the port: held (udp), served (link), or neither while the port changes hands; changed
// is closed when the mode ends.
type mode struct {
	udp     *net.UDPConn
	link    *link
	closed  bool
	changed chan struct{}
}

// group is a multicast group joined on an interface (its address, 0.0.0.0 for the system's choice).
type group struct{ addr, ifaddr netip.Addr }

var (
	errNoHolder  = errors.New("the EtherNet/IP I/O port is changing hands")
	errLinkEnded = errors.New("the holder of the EtherNet/IP I/O port stopped serving it")
)

func (p Port) open(ua *net.UDPAddr) (*Conn, error) {
	dir := p.Dir
	if dir == "" {
		dir = DefaultDir()
	}
	logf := p.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	c := &Conn{laddr: ua, sock: ipc.Endpoint(dir, fmt.Sprintf("ethernetip-io-%d", ua.Port)), logf: logf, done: make(chan struct{}),
		guests: map[*guest]struct{}{}, groups: map[group]int{}, own: map[group]int{}}
	c.st.Store(&mode{changed: make(chan struct{})})
	wait := p.Wait
	if wait <= 0 {
		wait = 3 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		held := c.hold()
		if held == nil {
			return c, nil
		}
		served := c.join()
		if served == nil {
			return c, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("UDP %d: %w, and no other EtherNet/IP role of this gateway serves it (%v)", ua.Port, held, served)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// set makes m the current mode and ends the previous one.
func (c *Conn) set(m mode) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.st.Load()
	if old.closed {
		return false
	}
	m.changed = make(chan struct{})
	c.st.Store(&m)
	close(old.changed)
	return true
}

// hold opens the port and the local socket the other roles are served on.
func (c *Conn) hold() error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	udp, err := net.ListenUDP("udp4", c.laddr)
	if err != nil {
		return err
	}
	ln, err := ipc.Listen(c.sock)
	if err != nil {
		// The role still has its port; the others cannot be served and say so.
		c.logf("EtherNet/IP I/O on UDP %d: no other role can be served (the local socket %s: %v)", c.laddr.Port, c.sock, err)
		ln = nil
	}
	c.ln, c.groups = ln, map[group]int{}
	if !c.set(mode{udp: udp}) {
		_ = udp.Close()
		if ln != nil {
			_ = ln.Close()
		}
		return net.ErrClosed
	}
	for g, n := range c.own {
		if err := c.joinSocket(udp, g, n); err != nil {
			c.logf("EtherNet/IP I/O: multicast group %s not joined again: %v", g.addr, err)
		}
	}
	if c.mcIf.IsValid() {
		if err := multicastInterface(udp, c.mcIf); err != nil {
			c.logf("EtherNet/IP I/O: multicast interface %s not set again: %v", c.mcIf, err)
		}
	}
	if ln != nil {
		c.wg.Go(func() { c.accept(udp, ln) })
	}
	c.logf("EtherNet/IP I/O on UDP %d: this role holds the port and serves the gateway's other EtherNet/IP roles on it", c.laddr.Port)
	return nil
}

// join is served by the role that holds the port.
func (c *Conn) join() error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	nc, err := ipc.Dial(c.sock)
	if err != nil {
		return err
	}
	l := newLink(nc)
	if !c.set(mode{link: l}) {
		l.close()
		return net.ErrClosed
	}
	c.wg.Go(func() {
		l.serve()
		c.lost(l)
	})
	for g, n := range c.own {
		for range n {
			if err := l.request(opJoin, g); err != nil {
				c.logf("EtherNet/IP I/O: multicast group %s not joined again: %v", g.addr, err)
			}
		}
	}
	if c.mcIf.IsValid() {
		if err := l.request(opInterface, group{ifaddr: c.mcIf}); err != nil {
			c.logf("EtherNet/IP I/O: multicast interface %s not set again: %v", c.mcIf, err)
		}
	}
	c.logf("EtherNet/IP I/O on UDP %d: another EtherNet/IP role of this gateway holds the port; this role's datagrams go through it", c.laddr.Port)
	return nil
}

// lost: the holder stopped serving the role, which takes the port over or is served by the next holder.
func (c *Conn) lost(l *link) {
	if m := c.st.Load(); m.link != l || !c.set(mode{}) {
		return
	}
	backoff := 20 * time.Millisecond
	for {
		if c.hold() == nil || c.join() == nil {
			return
		}
		select {
		case <-c.done:
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, time.Second)
	}
}

// ReadFromUDPAddrPort reads the next datagram of the role: one its connections consume, or, while the role holds the
// port and serves no other, any.
func (c *Conn) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		m := c.st.Load()
		switch {
		case m.closed:
			return 0, netip.AddrPort{}, net.ErrClosed
		case m.udp != nil:
			n, from, err := m.udp.ReadFromUDPAddrPort(b)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					continue
				}
				return n, from, err
			}
			if !c.forward(from, b[:n]) {
				return n, from, nil
			}
		case m.link != nil:
			select {
			case d := <-m.link.in:
				return copy(b, d.b), d.from, nil
			case <-m.changed:
			}
		default:
			<-m.changed
		}
	}
}

// forward hands a datagram that no connection of the role consumes to the roles it serves; it reports whether it did.
func (c *Conn) forward(from netip.AddrPort, b []byte) bool {
	msg, err := implicit.Decode(b)
	if err != nil {
		return false
	}
	if ep := c.ep.Load(); ep != nil && ep.Consumes(msg.ConnID) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.guests) == 0 {
		return false
	}
	f := frame(opData, from, b)
	for g := range c.guests {
		g.push(f)
	}
	return true
}

// WriteToUDPAddrPort sends a datagram from the port.
func (c *Conn) WriteToUDPAddrPort(b []byte, to netip.AddrPort) (int, error) {
	m := c.st.Load()
	switch {
	case m.closed:
		return 0, net.ErrClosed
	case m.udp != nil:
		return m.udp.WriteToUDPAddrPort(b, to)
	case m.link != nil:
		return m.link.send(to, b)
	}
	return 0, errNoHolder
}

// LocalAddr is the port's address, whoever holds it.
func (c *Conn) LocalAddr() net.Addr { return c.laddr }

// JoinGroup joins a multicast group on the port's socket.
func (c *Conn) JoinGroup(addr, ifaddr netip.Addr) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	g := group{addr, ifaddr}
	var err error
	switch m := c.st.Load(); {
	case m.udp != nil:
		err = c.joinSocket(m.udp, g, 1)
	case m.link != nil:
		err = m.link.request(opJoin, g)
	}
	if err == nil {
		c.own[g]++
	}
	return err
}

// LeaveGroup leaves a multicast group joined with JoinGroup.
func (c *Conn) LeaveGroup(addr, ifaddr netip.Addr) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	g := group{addr, ifaddr}
	if c.own[g] == 0 {
		return nil
	}
	if c.own[g]--; c.own[g] == 0 {
		delete(c.own, g)
	}
	switch m := c.st.Load(); {
	case m.udp != nil:
		return c.leaveSocket(m.udp, g, 1)
	case m.link != nil:
		return m.link.request(opLeave, g)
	}
	return nil
}

// SetMulticastInterface sets the interface the port's multicast datagrams leave from (the last role's that set one).
func (c *Conn) SetMulticastInterface(ifaddr netip.Addr) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.mcIf = ifaddr
	switch m := c.st.Load(); {
	case m.udp != nil:
		return multicastInterface(m.udp, ifaddr)
	case m.link != nil:
		return m.link.request(opInterface, group{ifaddr: ifaddr})
	}
	return nil
}

// Close closes the role's socket: a held port is free for the roles it served, which take it over.
func (c *Conn) Close() error {
	c.mu.Lock()
	m := c.st.Load()
	if m.closed {
		c.mu.Unlock()
		return nil
	}
	c.st.Store(&mode{closed: true, changed: make(chan struct{})})
	close(m.changed)
	close(c.done)
	guests := make([]*guest, 0, len(c.guests))
	for g := range c.guests {
		guests = append(guests, g)
	}
	c.mu.Unlock()
	// The local socket goes before the port: the role that takes the port over makes its own local socket at the
	// same path, which closing this one afterwards would remove.
	c.opMu.Lock()
	if c.ln != nil {
		_ = c.ln.Close()
	}
	c.opMu.Unlock()
	for _, g := range guests {
		g.close()
	}
	if m.link != nil {
		m.link.close()
	}
	var err error
	if m.udp != nil {
		err = m.udp.Close()
	}
	c.wg.Wait()
	return err
}

// joinSocket counts n joins of g on the port's socket, joining it on the first (under opMu).
func (c *Conn) joinSocket(udp *net.UDPConn, g group, n int) error {
	if c.groups[g] == 0 {
		if err := membership(udp, g, true); err != nil {
			return err
		}
	}
	c.groups[g] += n
	return nil
}

// leaveSocket counts n leaves of g, leaving it with the last (under opMu).
func (c *Conn) leaveSocket(udp *net.UDPConn, g group, n int) error {
	if c.groups[g] == 0 {
		return nil
	}
	if c.groups[g] -= n; c.groups[g] > 0 {
		return nil
	}
	delete(c.groups, g)
	return membership(udp, g, false)
}

func membership(udp *net.UDPConn, g group, join bool) error {
	ifi, err := interfaceOf(g.ifaddr)
	if err != nil {
		return err
	}
	p := ipv4.NewPacketConn(udp)
	ga := &net.UDPAddr{IP: g.addr.AsSlice()}
	if join {
		return p.JoinGroup(ifi, ga)
	}
	return p.LeaveGroup(ifi, ga)
}

func multicastInterface(udp *net.UDPConn, ifaddr netip.Addr) error {
	ifi, err := interfaceOf(ifaddr)
	if err != nil {
		return err
	}
	return ipv4.NewPacketConn(udp).SetMulticastInterface(ifi)
}

// interfaceOf is the interface with an IPv4 address, nil for 0.0.0.0 (the system's choice).
func interfaceOf(a netip.Addr) (*net.Interface, error) {
	if !a.IsValid() || a.IsUnspecified() {
		return nil, nil
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for i := range ifs {
		addrs, _ := ifs[i].Addrs()
		for _, x := range addrs {
			if n, ok := x.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap() == a {
					return &ifs[i], nil
				}
			}
		}
	}
	return nil, fmt.Errorf("no interface has the address %s", a)
}
