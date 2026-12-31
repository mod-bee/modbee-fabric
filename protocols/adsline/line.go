// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package adsline lets a Beckhoff controller be read and be a client at once. A TwinCAT router keeps one TCP connection
// for each partner: when this machine connects to a controller, the controller ends the connection it had to this
// machine, and sends its own requests down the new one. So the driver, which holds that connection, hands the requests
// on it to the ADS server of this machine (Both), and the server takes them as the controller's (Listen).
package adsline

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tcpHeader = 6
	amsHeader = 32

	notification  = 8 // the command that a server sends its client
	flagResponse  = 1
	flagCommand   = 4
	noSuchPort    = 6 // the code for: nobody has this AMS port
	maxRequest    = 4 << 20
	sendWithin    = 5 * time.Second
	reachWithin   = 2 * time.Second
	reachAgain    = time.Second
	waitingFrames = 256

	// introduction is the kind of frame with which the driver tells the server whose requests follow. No router has it.
	introduction = 0x4D42
	maxName      = 64
)

var servedPort atomic.Int32

// Port is where the ADS server of this machine listens: that of this process, else MODBEE_ADS_PORT, else 48898.
func Port() int {
	if p := servedPort.Load(); p != 0 {
		return int(p)
	}
	if p, err := strconv.Atoi(os.Getenv("MODBEE_ADS_PORT")); err == nil && p > 0 && p < 1<<16 {
		return p
	}
	return 48898
}

// Both is a connection to a controller for a client of go-ads, from which the controller's own requests are taken out:
// the ADS server of this machine answers them, on the same connection.
func Both(c net.Conn) net.Conn {
	b := &both{Conn: c, asked: make(chan []byte, waitingFrames), reach: func(ctx context.Context) (net.Conn, error) { return introduce(ctx, c) }}
	b.ctx, b.end = context.WithCancel(context.Background())
	return b
}

type both struct {
	net.Conn
	ctx   context.Context
	end   context.CancelFunc
	reach func(context.Context) (net.Conn, error)

	// Of the one reader: what it gets next, how much of its frame is still to come, and the frame that is being read.
	next  []byte
	pass  int
	frame []byte
	need  int // how much of it is read before it is looked at again
	skip  int // of a request that is too long

	// turn is held while a frame is written: from its first byte to its last.
	turn    sync.Mutex
	writing bool
	head    []byte
	left    int

	once  sync.Once
	asked chan []byte
}

func (b *both) Close() error {
	b.end()
	return b.Conn.Close()
}

// Read gives the client all but the requests of the controller.
func (b *both) Read(p []byte) (int, error) {
	for {
		switch {
		case len(p) == 0:
			return 0, nil
		case len(b.next) > 0:
			n := copy(p, b.next)
			b.next = b.next[n:]
			return n, nil
		case b.pass > 0:
			n, err := b.Conn.Read(p[:min(len(p), b.pass)])
			b.pass -= n
			return n, err
		case b.skip > 0:
			n, err := b.Conn.Read(make([]byte, min(b.skip, 64<<10)))
			if b.skip -= n; err != nil {
				return 0, err
			}
			continue
		}
		// A frame's own header, then that of AMS when it has one, then a request to its end.
		want := max(b.need, tcpHeader)
		if len(b.frame) < want {
			part := make([]byte, min(want-len(b.frame), 64<<10))
			n, err := b.Conn.Read(part)
			if b.frame = append(b.frame, part[:n]...); err != nil {
				return 0, err
			}
			continue
		}
		length := int(binary.LittleEndian.Uint32(b.frame[2:]))
		switch {
		case b.need == 0 && (b.frame[0] != 0 || b.frame[1] != 0 || length < amsHeader):
			b.next, b.pass, b.frame = b.frame, length, nil
		case b.need == 0:
			b.need = tcpHeader + amsHeader
		case !request(b.frame[tcpHeader:]):
			b.next, b.pass, b.frame, b.need = b.frame, length-amsHeader, nil, 0
		case length > maxRequest:
			b.skip, b.frame, b.need = length-amsHeader, nil, 0
		case len(b.frame) < tcpHeader+length:
			b.need = tcpHeader + length
		default:
			b.hand(b.frame)
			b.frame, b.need = nil, 0
		}
	}
}

// request: an AMS header of what a client asks, and not of an answer or of a notification to one.
func request(h []byte) bool {
	flags := binary.LittleEndian.Uint16(h[18:])
	return flags&flagCommand != 0 && flags&flagResponse == 0 && binary.LittleEndian.Uint16(h[16:]) != notification
}

// hand gives a request to the server; one that finds no room is answered that nobody is there.
func (b *both) hand(frame []byte) {
	b.once.Do(func() { go b.serve() })
	select {
	case b.asked <- frame:
	default:
		b.refuse(frame)
	}
}

// refuse answers a request that nobody has its AMS port, as a router without a server does.
func (b *both) refuse(frame []byte) {
	a := bytes.Clone(frame[:tcpHeader+amsHeader])
	h := a[tcpHeader:]
	binary.LittleEndian.PutUint32(a[2:], amsHeader)
	copy(h[:8], frame[tcpHeader+8:])
	copy(h[8:16], frame[tcpHeader:])
	binary.LittleEndian.PutUint16(h[18:], flagCommand|flagResponse)
	binary.LittleEndian.PutUint32(h[20:], 0)
	binary.LittleEndian.PutUint32(h[24:], noSuchPort)
	_ = b.send(a)
}

// send writes a whole frame between those of the client.
func (b *both) send(frame []byte) error {
	b.turn.Lock()
	defer b.turn.Unlock()
	if b.ctx.Err() != nil {
		return net.ErrClosed
	}
	if err := b.SetWriteDeadline(time.Now().Add(sendWithin)); err != nil {
		return err
	}
	_, err := b.Conn.Write(frame)
	if err != nil {
		_ = b.Close() // a part of a frame went out: nothing can follow it
	}
	return err
}

// Write is the client's: a frame may come in several parts, and nothing of the server's goes between them.
func (b *both) Write(p []byte) (int, error) {
	if !b.writing {
		b.turn.Lock()
		b.writing = true
	}
	n, err := b.Conn.Write(p)
	for q := p[:n]; len(q) > 0; {
		if b.left > 0 {
			k := min(b.left, len(q))
			b.left, q = b.left-k, q[k:]
			continue
		}
		k := min(tcpHeader-len(b.head), len(q))
		if b.head, q = append(b.head, q[:k]...), q[k:]; len(b.head) == tcpHeader {
			b.left, b.head = int(binary.LittleEndian.Uint32(b.head[2:])), b.head[:0]
		}
	}
	if err != nil || b.left == 0 && len(b.head) == 0 {
		b.writing = false
		b.turn.Unlock()
	}
	return n, err
}

// serve hands the controller's requests to the server while the connection lasts. The server is asked for when there is
// a request for it: it may be off, or let this controller in later.
func (b *both) serve() {
	var up net.Conn
	var gone chan struct{}
	var tried time.Time
	defer func() {
		if up != nil {
			_ = up.Close()
		}
	}()
	for {
		var frame []byte
		select {
		case <-b.ctx.Done():
			return
		case frame = <-b.asked:
		}
		if up != nil {
			select {
			case <-gone:
				_ = up.Close()
				up = nil
			default:
			}
		}
		if up == nil && time.Since(tried) > reachAgain {
			ctx, cancel := context.WithTimeout(b.ctx, reachWithin)
			c, err := b.reach(ctx)
			cancel()
			if tried = time.Now(); err == nil {
				up, gone = c, make(chan struct{})
				go b.answers(c, gone)
			}
		}
		if up == nil {
			b.refuse(frame)
			continue
		}
		_ = up.SetWriteDeadline(time.Now().Add(sendWithin))
		if _, err := up.Write(frame); err != nil {
			_ = up.Close()
			up = nil
			b.refuse(frame)
		}
	}
}

// answers brings what the server sends to the controller: answers, and the values it subscribed to.
func (b *both) answers(up net.Conn, gone chan struct{}) {
	defer close(gone)
	stop := context.AfterFunc(b.ctx, func() { _ = up.Close() })
	defer stop()
	head := make([]byte, tcpHeader)
	for {
		if _, err := io.ReadFull(up, head); err != nil {
			return
		}
		frame := make([]byte, tcpHeader+int(binary.LittleEndian.Uint32(head[2:])))
		copy(frame, head)
		if _, err := io.ReadFull(up, frame[tcpHeader:]); err != nil || b.send(frame) != nil {
			return
		}
	}
}

// introduce connects to the server of this machine, and tells it who is at the other end of line.
func introduce(ctx context.Context, line net.Conn) (net.Conn, error) {
	port := strconv.Itoa(Port())
	hosts := []string{"127.0.0.1"}
	if own, err := netip.ParseAddrPort(line.LocalAddr().String()); err == nil && !own.Addr().IsLoopback() {
		hosts = append(hosts, own.Addr().Unmap().String()) // a server that listens on this address alone
	}
	var errs error
	for _, host := range hosts {
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if err = hello(ctx, c, line.RemoteAddr().String()); err == nil {
			return c, nil
		}
		_ = c.Close()
		errs = errors.Join(errs, err)
	}
	return nil, errs
}

func hello(ctx context.Context, c net.Conn, who string) error {
	at, ok := ctx.Deadline()
	if !ok {
		at = time.Now().Add(reachWithin)
	}
	_ = c.SetDeadline(at)
	b := binary.LittleEndian.AppendUint16(nil, introduction)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(who)))
	if _, err := c.Write(append(b, who...)); err != nil {
		return err
	}
	// TwinCAT itself may have the port on this machine, and does not answer this.
	back := make([]byte, tcpHeader)
	if _, err := io.ReadFull(c, back); err != nil {
		return err
	}
	if !bytes.Equal(back, []byte{introduction & 0xFF, introduction >> 8, 0, 0, 0, 0}) {
		return fmt.Errorf("%s is not this machine's ADS server", c.RemoteAddr())
	}
	return c.SetDeadline(time.Time{})
}
