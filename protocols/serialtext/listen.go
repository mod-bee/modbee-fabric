// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The two lines on which the device comes to the gateway: `udp` (the gateway takes datagrams on a port) and
// `tcp-listen` (the gateway takes the device's TCP connection). Both are read by the same reader as every line.

// errNoDevice: a send on a line the device comes to, before it has: refused, never a failed line.
var errNoDevice = errors.New("no device to send to yet")

// errNewPeer: the bytes from here on are another sender's, so a message begun by the one before is dropped.
var errNewPeer = errors.New("another device connected")

// datagramLine is a line whose every Read is one whole datagram: the message it ends is not continued by the next.
type datagramLine interface{ datagrams() }

// listenAddr is the address a listening line binds: the bind address (blank = every address of the gateway) and port.
func (s *settings) listenAddr() string {
	return net.JoinHostPort(strings.TrimSpace(s.BindAddress), strconv.Itoa(s.ListenPort))
}

// portTaken says why the gateway cannot listen: a port in use is named as such (Test opens the port too, so it is
// tested while its connection is not read).
func portTaken(what string, s *settings, err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("port %d on the gateway is already in use (by another connection or program, or by this connection while it is read: test it with Read this connection off)", s.ListenPort)
	}
	return fmt.Errorf("cannot take %s on %s: %w", what, s.listenAddr(), err)
}

// ---- UDP ---------------------------------------------------------------------------------------------------------

type udpLine struct {
	pc     net.PacketConn
	only   *net.UDPAddr // the one sender taken (port 0 = any port of that host), nil = anyone
	sendTo *net.UDPAddr // where a send goes, nil = the last sender

	mu   sync.Mutex
	last net.Addr
}

func (*udpLine) datagrams() {}

func openUDP(s *settings) (*udpLine, error) {
	l := &udpLine{}
	var err error
	if f := strings.TrimSpace(s.OnlyFrom); f != "" {
		if l.only, err = udpAddr(f); err != nil {
			return nil, fmt.Errorf("only from %q: %w", f, err)
		}
	}
	if t := strings.TrimSpace(s.SendTo); t != "" {
		if l.sendTo, err = udpAddr(t); err != nil || l.sendTo.Port == 0 {
			return nil, fmt.Errorf("send to %q: a host and its port, like 192.168.0.20:9004", t)
		}
	}
	if l.pc, err = net.ListenPacket("udp", s.listenAddr()); err != nil {
		return nil, portTaken("datagrams", s, err)
	}
	return l, nil
}

// udpAddr reads a host or host:port (a port of 0 or none: any port).
func udpAddr(a string) (*net.UDPAddr, error) {
	if _, _, err := net.SplitHostPort(a); err != nil {
		a = net.JoinHostPort(a, "0")
	}
	return net.ResolveUDPAddr("udp", a)
}

func (l *udpLine) takes(from net.Addr) bool {
	if l.only == nil {
		return true
	}
	u, ok := from.(*net.UDPAddr)
	return ok && u.IP.Equal(l.only.IP) && (l.only.Port == 0 || u.Port == l.only.Port)
}

// Read returns the next datagram from a sender the line takes; the others are dropped.
func (l *udpLine) Read(b []byte) (int, error) {
	for {
		n, from, err := l.pc.ReadFrom(b)
		if err != nil {
			return 0, err
		}
		if !l.takes(from) {
			continue
		}
		l.mu.Lock()
		l.last = from
		l.mu.Unlock()
		return n, nil
	}
}

// Write sends one datagram: to the device address when one is set, else to the last sender.
func (l *udpLine) Write(b []byte) (int, error) {
	var to net.Addr = l.sendTo
	if l.sendTo == nil {
		l.mu.Lock()
		to = l.last
		l.mu.Unlock()
	}
	if to == nil {
		return 0, fmt.Errorf("%w: none has sent anything (or set Send to)", errNoDevice)
	}
	return l.pc.WriteTo(b, to)
}

func (l *udpLine) Close() error { return l.pc.Close() }

// ---- TCP, the device connects ------------------------------------------------------------------------------------

// tcpListenLine takes the device's TCP connection. A device keeps one; a new connection replaces the one before (a
// reader that restarts often leaves its old connection half open), which is closed. While none is open the line waits.
type tcpListenLine struct {
	ln    net.Listener
	conns chan net.Conn
	done  chan struct{}

	mu   sync.Mutex
	cur  net.Conn
	gone bool
}

func openTCPListen(s *settings) (*tcpListenLine, error) {
	ln, err := net.Listen("tcp", s.listenAddr())
	if err != nil {
		return nil, portTaken("connections", s, err)
	}
	l := &tcpListenLine{ln: ln, conns: make(chan net.Conn), done: make(chan struct{})}
	go l.accept()
	return l, nil
}

func (l *tcpListenLine) accept() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return // closed
		}
		select {
		case l.conns <- c:
		case <-l.done:
			_ = c.Close()
			return
		}
	}
}

// Read reads the connected device; with none, it waits for one. A new connection says errNewPeer once.
func (l *tcpListenLine) Read(b []byte) (int, error) {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	if cur == nil {
		return 0, l.next()
	}
	type result struct {
		n   int
		err error
	}
	got := make(chan result, 1)
	go func() {
		n, err := cur.Read(b)
		got <- result{n, err}
	}()
	select {
	case r := <-got:
		if r.err != nil && !l.closed() {
			l.drop(cur) // the device hung up: wait for its next connection
			if r.n > 0 {
				return r.n, nil
			}
			return 0, l.next()
		}
		return r.n, r.err
	case c, ok := <-l.conns:
		if !ok {
			return 0, net.ErrClosed
		}
		l.take(c)
		<-got // the old connection, closed by take, ends its read
		return 0, errNewPeer
	case <-l.done:
		return 0, net.ErrClosed
	}
}

// next waits for a connection and takes it.
func (l *tcpListenLine) next() error {
	select {
	case c := <-l.conns:
		l.take(c)
		return errNewPeer
	case <-l.done:
		return net.ErrClosed
	}
}

func (l *tcpListenLine) take(c net.Conn) {
	l.mu.Lock()
	old := l.cur
	l.cur = c
	l.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (l *tcpListenLine) drop(c net.Conn) {
	l.mu.Lock()
	if l.cur == c {
		l.cur = nil
	}
	l.mu.Unlock()
	_ = c.Close()
}

func (l *tcpListenLine) closed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gone
}

// Write sends to the connected device.
func (l *tcpListenLine) Write(b []byte) (int, error) {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	if cur == nil {
		return 0, fmt.Errorf("%w: none is connected to the gateway", errNoDevice)
	}
	return cur.Write(b)
}

func (l *tcpListenLine) Close() error {
	l.mu.Lock()
	if l.gone {
		l.mu.Unlock()
		return nil
	}
	l.gone = true
	cur := l.cur
	l.cur = nil
	l.mu.Unlock()
	close(l.done)
	if cur != nil {
		_ = cur.Close()
	}
	return l.ln.Close()
}

var _ io.ReadWriteCloser = (*tcpListenLine)(nil)

// SetWriteDeadline bounds a send to the connected device.
func (l *tcpListenLine) SetWriteDeadline(t time.Time) error {
	l.mu.Lock()
	cur := l.cur
	l.mu.Unlock()
	if cur == nil {
		return nil
	}
	return cur.SetWriteDeadline(t)
}
