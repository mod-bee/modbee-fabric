// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ethernetipio

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// The local socket carries frames: a 4-byte length, an operation, its body. A served role opens it with hello.
const (
	// opData, holder to role: a datagram received on the port (its sender, the datagram).
	opData byte = 'D'
	// opSend, role to holder: a datagram to send from the port (its destination, the datagram).
	opSend byte = 'S'
	// opJoin, opLeave, opInterface, role to holder: a request (its number, a group and an interface address);
	// opResult answers it (its number, an error's text or nothing).
	opJoin      byte = 'J'
	opLeave     byte = 'L'
	opInterface byte = 'I'
	opResult    byte = 'R'
)

var hello = []byte("MBEIPIO1")

// maxFrame is a frame with the largest datagram.
const maxFrame = 1 + 18 + 65535

// queued is how many frames wait for a slow reader before more are dropped, as a full socket buffer drops datagrams.
const queued = 512

// requestTimeout bounds a request to the holder.
const requestTimeout = 5 * time.Second

// frame encodes a datagram frame.
func frame(op byte, addr netip.AddrPort, b []byte) []byte {
	f := make([]byte, 4, 4+1+18+len(b))
	f = append(f, op)
	a := addr.Addr().As16()
	f = append(f, a[:]...)
	f = binary.BigEndian.AppendUint16(f, addr.Port())
	f = append(f, b...)
	binary.BigEndian.PutUint32(f, uint32(len(f)-4))
	return f
}

// request encodes a request frame.
func requestFrame(op byte, id uint32, g group) []byte {
	f := make([]byte, 4, 4+1+4+8)
	f = append(f, op)
	f = binary.BigEndian.AppendUint32(f, id)
	f = append(f, as4(g.addr)...)
	f = append(f, as4(g.ifaddr)...)
	binary.BigEndian.PutUint32(f, uint32(len(f)-4))
	return f
}

func resultFrame(id uint32, err error) []byte {
	f := make([]byte, 4, 4+1+4+64)
	f = append(f, opResult)
	f = binary.BigEndian.AppendUint32(f, id)
	if err != nil {
		f = append(f, err.Error()...)
	}
	binary.BigEndian.PutUint32(f, uint32(len(f)-4))
	return f
}

func as4(a netip.Addr) []byte {
	if !a.IsValid() {
		a = netip.IPv4Unspecified()
	}
	b := a.Unmap().As4()
	return b[:]
}

// readFrame reads one frame: its operation and body.
func readFrame(r io.Reader, buf []byte) (byte, []byte, error) {
	if _, err := io.ReadFull(r, buf[:4]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(buf[:4])
	if n < 1 || n > maxFrame {
		return 0, nil, fmt.Errorf("a frame of %d bytes", n)
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:n], nil
}

func datagramOf(body []byte) (netip.AddrPort, []byte, error) {
	if len(body) < 18 {
		return netip.AddrPort{}, nil, errors.New("a short datagram frame")
	}
	addr := netip.AddrFrom16([16]byte(body[:16])).Unmap()
	return netip.AddrPortFrom(addr, binary.BigEndian.Uint16(body[16:18])), body[18:], nil
}

func requestOf(body []byte) (uint32, group, error) {
	if len(body) != 12 {
		return 0, group{}, errors.New("a request frame of the wrong size")
	}
	return binary.BigEndian.Uint32(body), group{netip.AddrFrom4([4]byte(body[4:8])), netip.AddrFrom4([4]byte(body[8:12]))}, nil
}

// datagram is one received by the holder for a served role.
type datagram struct {
	from netip.AddrPort
	b    []byte
}

// link is a served role's end of the local socket.
type link struct {
	nc   net.Conn
	in   chan datagram
	out  chan []byte
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	next uint32
	wait map[uint32]chan error
}

func newLink(nc net.Conn) *link {
	return &link{nc: nc, in: make(chan datagram, queued), out: make(chan []byte, queued), done: make(chan struct{}), wait: map[uint32]chan error{}}
}

// serve says hello, writes the queued frames and reads the holder's until the socket ends.
func (l *link) serve() {
	defer l.close()
	if _, err := l.nc.Write(hello); err != nil {
		return
	}
	go func() {
		defer l.close()
		for {
			select {
			case f := <-l.out:
				if _, err := l.nc.Write(f); err != nil {
					return
				}
			case <-l.done:
				return
			}
		}
	}()
	r := bufio.NewReaderSize(l.nc, 64<<10)
	buf := make([]byte, maxFrame)
	for {
		op, body, err := readFrame(r, buf)
		if err != nil {
			return
		}
		switch op {
		case opData:
			from, b, err := datagramOf(body)
			if err != nil {
				return
			}
			select {
			case l.in <- datagram{from, append([]byte(nil), b...)}:
			default: // the role is not keeping up: dropped, as a full socket buffer drops it
			}
		case opResult:
			if len(body) < 4 {
				return
			}
			id := binary.BigEndian.Uint32(body)
			var res error
			if len(body) > 4 {
				res = errors.New(string(body[4:]))
			}
			l.mu.Lock()
			ch := l.wait[id]
			delete(l.wait, id)
			l.mu.Unlock()
			if ch != nil {
				ch <- res
			}
		default:
			return
		}
	}
}

func (l *link) close() {
	l.once.Do(func() {
		close(l.done)
		_ = l.nc.Close()
	})
}

// send queues a datagram for the holder to send from the port.
func (l *link) send(to netip.AddrPort, b []byte) (int, error) {
	select {
	case <-l.done:
		return 0, errLinkEnded
	default:
	}
	select {
	case l.out <- frame(opSend, to, b):
		return len(b), nil
	default:
		return 0, errors.New("the holder of the EtherNet/IP I/O port is not keeping up: datagram dropped")
	}
}

// request asks the holder to join or leave a group or to set the multicast interface, and waits for its answer.
func (l *link) request(op byte, g group) error {
	ch := make(chan error, 1)
	l.mu.Lock()
	l.next++
	id := l.next
	l.wait[id] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.wait, id)
		l.mu.Unlock()
	}()
	t := time.NewTimer(requestTimeout)
	defer t.Stop()
	select {
	case l.out <- requestFrame(op, id, g):
	case <-l.done:
		return errLinkEnded
	case <-t.C:
		return errors.New("the holder of the EtherNet/IP I/O port did not answer")
	}
	select {
	case err := <-ch:
		return err
	case <-l.done:
		return errLinkEnded
	case <-t.C:
		return errors.New("the holder of the EtherNet/IP I/O port did not answer")
	}
}

// guest is a served role, at the holder.
type guest struct {
	nc     net.Conn
	out    chan []byte
	done   chan struct{}
	once   sync.Once
	groups map[group]int // its memberships (under the holder's opMu)
}

// push queues a frame for the role; a role that is not keeping up loses it.
func (g *guest) push(f []byte) {
	select {
	case g.out <- f:
	default:
	}
}

func (g *guest) close() {
	g.once.Do(func() {
		close(g.done)
		_ = g.nc.Close()
	})
}

// accept serves the roles that connect to the holder's local socket.
func (c *Conn) accept(udp *net.UDPConn, ln net.Listener) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		g := &guest{nc: nc, out: make(chan []byte, queued), done: make(chan struct{}), groups: map[group]int{}}
		c.mu.Lock()
		if c.st.Load().udp != udp {
			c.mu.Unlock()
			_ = nc.Close()
			return
		}
		c.guests[g] = struct{}{}
		c.mu.Unlock()
		c.wg.Go(func() { c.serveGuest(udp, g) })
	}
}

// serveGuest sends what a served role asks for and writes it the frames queued for it, until either ends.
func (c *Conn) serveGuest(udp *net.UDPConn, g *guest) {
	defer func() {
		g.close()
		c.mu.Lock()
		delete(c.guests, g)
		c.mu.Unlock()
		c.opMu.Lock()
		for gr, n := range g.groups {
			_ = c.leaveSocket(udp, gr, n)
		}
		c.opMu.Unlock()
	}()
	r := bufio.NewReaderSize(g.nc, 64<<10)
	h := make([]byte, len(hello))
	_ = g.nc.SetReadDeadline(time.Now().Add(requestTimeout))
	if _, err := io.ReadFull(r, h); err != nil || string(h) != string(hello) {
		return
	}
	_ = g.nc.SetReadDeadline(time.Time{})
	c.wg.Go(func() {
		defer g.close()
		for {
			select {
			case f := <-g.out:
				if _, err := g.nc.Write(f); err != nil {
					return
				}
			case <-g.done:
				return
			}
		}
	})
	c.logf("EtherNet/IP I/O on UDP %d: serving another EtherNet/IP role of this gateway", c.laddr.Port)
	buf := make([]byte, maxFrame)
	for {
		op, body, err := readFrame(r, buf)
		if err != nil {
			return
		}
		switch op {
		case opSend:
			to, b, err := datagramOf(body)
			if err != nil {
				return
			}
			_, _ = udp.WriteToUDPAddrPort(b, to)
		case opJoin, opLeave, opInterface:
			id, gr, err := requestOf(body)
			if err != nil {
				return
			}
			select {
			case g.out <- resultFrame(id, c.guestRequest(udp, g, op, gr)):
			case <-g.done:
				return
			}
		default:
			return
		}
	}
}

// guestRequest does what a served role asked for on the port's socket.
func (c *Conn) guestRequest(udp *net.UDPConn, g *guest, op byte, gr group) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	switch op {
	case opJoin:
		if err := c.joinSocket(udp, gr, 1); err != nil {
			return err
		}
		g.groups[gr]++
	case opLeave:
		if g.groups[gr] == 0 {
			return nil
		}
		if g.groups[gr]--; g.groups[gr] == 0 {
			delete(g.groups, gr)
		}
		return c.leaveSocket(udp, gr, 1)
	case opInterface:
		return multicastInterface(udp, gr.ifaddr)
	}
	return nil
}
