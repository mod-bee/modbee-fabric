// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"net"
	"sync/atomic"
)

// DialContext connects to a device over TCP. Closed while the device has not answered what was last sent to it, the
// connection takes back what is still in the line: closed the ordinary way, the operating system goes on sending it for
// minutes, and a write long given up reaches the device when the line is whole again.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	t, ok := c.(*net.TCPConn)
	if !ok {
		return c, nil
	}
	return &tcpLine{TCPConn: t}, nil
}

// Dialer is DialContext for a library that asks for a net.Dialer's shape.
type Dialer struct{}

func (Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return DialContext(ctx, network, addr)
}

type tcpLine struct {
	*net.TCPConn
	unanswered atomic.Bool
}

func (l *tcpLine) Write(b []byte) (int, error) {
	l.unanswered.Store(true)
	return l.TCPConn.Write(b)
}

func (l *tcpLine) Read(b []byte) (int, error) {
	n, err := l.TCPConn.Read(b)
	if n > 0 {
		l.unanswered.Store(false)
	}
	return n, err
}

func (l *tcpLine) Close() error {
	if l.unanswered.Load() {
		_ = l.SetLinger(0)
	}
	return l.TCPConn.Close()
}
