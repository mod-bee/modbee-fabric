// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Service is what of a machine may be used: a run of ports of one protocol, "tcp" or "udp".
type Service struct {
	Protocol string `json:"protocol"`
	First    uint16 `json:"first"`
	Last     uint16 `json:"last"`
}

// serves says whether services let a port be used; nil: every one.
func serves(all []Service, protocol string, port uint16) bool {
	if all == nil {
		return true
	}
	for _, s := range all {
		if s.Protocol == protocol && s.First <= port && port <= s.Last {
			return true
		}
	}
	return false
}

// Who says whether a machine may use what is shown to it.
type Who func(netip.Addr) bool

// dialer is a Client's Dial.
type dialer func(ctx context.Context, network, address string) (net.Conn, error)

// Show hands every connection that comes to l on to address at the other end, until ctx ends or l is closed. A
// connection the machine there does not take is broken off.
func (c *Client) Show(ctx context.Context, l net.Listener, address string, who Who) {
	show(ctx, l, address, who, c.Dial)
}

// ShowPackets does for the datagrams that come to p what Show does for connections: each sender has a flow of its own
// until neither side has sent for a while.
func (c *Client) ShowPackets(ctx context.Context, p net.PacketConn, address string, who Who) {
	showPackets(ctx, p, address, who, c.Dial)
}

func show(ctx context.Context, l net.Listener, address string, who Who, dial dialer) {
	defer context.AfterFunc(ctx, func() { _ = l.Close() })()
	places := make(chan struct{}, tcpAtOnce)
	for {
		in, err := l.Accept()
		if err != nil {
			if l.Addr() == nil || ctx.Err() != nil || !temporary(err) {
				return
			}
			time.Sleep(50 * time.Millisecond) // out of files for a moment: the next may be taken
			continue
		}
		if !may(who, in.RemoteAddr()) {
			broken(in)
			continue
		}
		select {
		case places <- struct{}{}:
		default:
			broken(in)
			continue
		}
		go func() {
			defer func() { <-places }()
			within, cancel := context.WithTimeout(ctx, 2*dialTimeout)
			out, err := dial(within, "tcp", address)
			cancel()
			if err != nil {
				broken(in)
				return
			}
			splice(ctx, in, out)
		}()
	}
}

// temporary: an accept that failed for want of something may work the next time; a closed listener never does.
func temporary(err error) bool {
	e, ok := err.(interface{ Temporary() bool })
	return ok && e.Temporary()
}

// broken ends a connection as a machine that refuses one would.
func broken(c net.Conn) {
	if t, ok := c.(*net.TCPConn); ok {
		_ = t.SetLinger(0)
	}
	_ = c.Close()
}

func may(who Who, from net.Addr) bool {
	if who == nil {
		return true
	}
	ap, err := netip.ParseAddrPort(from.String())
	return err == nil && who(ap.Addr().Unmap())
}

// sender is whoever sends datagrams to a shown machine, as one end of their flow.
type sender struct {
	net.PacketConn
	to net.Addr
	in chan []byte
	// over is closed with the flow.
	over chan struct{}
	once sync.Once
	mu   sync.Mutex
	late time.Time
}

func showPackets(ctx context.Context, p net.PacketConn, address string, who Who, dial dialer) {
	defer context.AfterFunc(ctx, func() { _ = p.Close() })()
	var mu sync.Mutex
	flows := map[string]*sender{}
	buf := make([]byte, 65536)
	for {
		n, from, err := p.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || !temporary(err) {
				return
			}
			continue
		}
		if !may(who, from) {
			continue
		}
		key := from.String()
		mu.Lock()
		f := flows[key]
		if f == nil {
			if len(flows) >= udpAtOnce {
				mu.Unlock()
				continue
			}
			f = &sender{PacketConn: p, to: from, in: make(chan []byte, 64), over: make(chan struct{})}
			flows[key] = f
			go func() {
				defer func() { mu.Lock(); delete(flows, key); mu.Unlock() }()
				out, err := dial(ctx, "udp", address)
				if err != nil {
					return
				}
				relayDatagrams(ctx, f, out)
			}()
		}
		mu.Unlock()
		select {
		case f.in <- append([]byte(nil), buf[:n]...):
		default: // as a busy router does
		}
	}
}

// A sender is one end of relayDatagrams: what it sent is read, what is written goes to it.

func (f *sender) Read(b []byte) (int, error) {
	f.mu.Lock()
	late := f.late
	f.mu.Unlock()
	t := time.NewTimer(time.Until(late))
	defer t.Stop()
	select {
	case d := <-f.in:
		return copy(b, d), nil
	case <-f.over:
		return 0, net.ErrClosed
	case <-t.C:
		return 0, errLate{}
	}
}
func (f *sender) Write(b []byte) (int, error) { return f.WriteTo(b, f.to) }
func (f *sender) Close() error                { f.once.Do(func() { close(f.over) }); return nil }
func (f *sender) RemoteAddr() net.Addr        { return f.to }
func (f *sender) SetReadDeadline(at time.Time) error {
	f.mu.Lock()
	f.late = at
	f.mu.Unlock()
	return nil
}
func (f *sender) SetWriteDeadline(at time.Time) error { return nil }
func (f *sender) SetDeadline(at time.Time) error      { return f.SetReadDeadline(at) }

type errLate struct{}

func (errLate) Error() string   { return "nothing came in time" }
func (errLate) Timeout() bool   { return true }
func (errLate) Temporary() bool { return true }
