// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsline

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Listen gives an ADS server the connections of ln, and among them the requests that controllers sent down the driver's
// connections: each as a connection of the controller itself. Only this machine can say for whom it speaks. A connection
// of this machine is given to the server with its first bytes, or closed when none come within wait.
func Listen(ln net.Listener, wait time.Duration) net.Listener {
	l := &listener{Listener: ln, wait: wait, in: make(chan net.Conn), done: make(chan struct{})}
	if at, ok := ln.Addr().(*net.TCPAddr); ok {
		l.port = int32(at.Port)
		servedPort.Store(l.port)
	}
	go l.accept()
	return l
}

type listener struct {
	net.Listener
	wait time.Duration
	port int32
	in   chan net.Conn
	once sync.Once
	done chan struct{}
	err  error // why it ended; read once done is closed
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.in:
		return c, nil
	case <-l.done:
		return nil, l.err
	}
}

func (l *listener) Close() error {
	servedPort.CompareAndSwap(l.port, 0)
	err := l.Listener.Close()
	l.finish(net.ErrClosed)
	return err
}

func (l *listener) finish(err error) {
	l.once.Do(func() {
		l.err = err
		close(l.done)
	})
}

func (l *listener) accept() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			l.finish(err)
			return
		}
		if !fromHere(c) {
			l.give(c)
			continue
		}
		go func() {
			if c, err := l.met(c); err == nil {
				l.give(c)
			}
		}()
	}
}

func (l *listener) give(c net.Conn) {
	select {
	case l.in <- c:
	case <-l.done:
		_ = c.Close()
	}
}

// fromHere: both ends of a connection are this machine's.
func fromHere(c net.Conn) bool {
	a, err := netip.ParseAddrPort(c.RemoteAddr().String())
	b, berr := netip.ParseAddrPort(c.LocalAddr().String())
	return err == nil && berr == nil && (a.Addr().Unmap() == b.Addr().Unmap() || a.Addr().Unmap().IsLoopback())
}

// met reads the first bytes of a connection of this machine: an introduction, or what its own client asks.
func (l *listener) met(c net.Conn) (_ net.Conn, err error) {
	defer func() {
		if err != nil {
			_ = c.Close()
		}
	}()
	_ = c.SetDeadline(time.Now().Add(l.wait))
	head := make([]byte, tcpHeader)
	n, err := io.ReadFull(c, head[:2])
	if err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint16(head) != introduction {
		return &named{Conn: c, first: bytes.NewReader(head[:n])}, c.SetDeadline(time.Time{})
	}
	if _, err = io.ReadFull(c, head[2:]); err != nil {
		return nil, err
	}
	name := make([]byte, min(binary.LittleEndian.Uint32(head[2:]), maxName))
	if _, err = io.ReadFull(c, name); err != nil {
		return nil, err
	}
	who, err := netip.ParseAddrPort(string(name))
	if err != nil {
		return nil, err
	}
	if _, err = c.Write([]byte{introduction & 0xFF, introduction >> 8, 0, 0, 0, 0}); err != nil {
		return nil, err
	}
	return &named{Conn: c, first: bytes.NewReader(nil), who: net.TCPAddrFromAddrPort(who)}, c.SetDeadline(time.Time{})
}

// named is a connection whose first bytes were read, and that may be somebody else's.
type named struct {
	net.Conn
	first *bytes.Reader
	who   net.Addr // nil: its own
}

func (n *named) Read(p []byte) (int, error) {
	if n.first.Len() > 0 {
		return n.first.Read(p)
	}
	return n.Conn.Read(p)
}

func (n *named) RemoteAddr() net.Addr {
	if n.who != nil {
		return n.who
	}
	return n.Conn.RemoteAddr()
}
