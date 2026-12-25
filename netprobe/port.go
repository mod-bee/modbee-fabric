// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

// PortAnswer is what opening a TCP connection to a port gave.
type PortAnswer string

const (
	// Open: something takes connections there.
	Open PortAnswer = "open"
	// Refused: the device is there, and nothing takes connections on that port.
	Refused PortAnswer = "refused"
	// Dropped: nothing came back: something on the way drops it, or the device has no connection left to give.
	Dropped PortAnswer = "no-answer"
	// Unreached: nobody has the address, or there is no way to it.
	Unreached PortAnswer = "unreached"
)

// Tried is one port's answer.
type Tried struct {
	Port   uint16
	Answer PortAnswer
	Took   time.Duration
}

// TryPort opens a TCP connection and closes it properly, with nothing sent: a controller has few connections to give, so
// it gets this one back at once.
func TryPort(ctx context.Context, to netip.Addr, port uint16, wait time.Duration) (Tried, error) {
	if err := ctx.Err(); err != nil {
		return Tried{}, err
	}
	start := time.Now()
	c, err := (&net.Dialer{Timeout: wait, KeepAlive: -1}).DialContext(ctx, "tcp", netip.AddrPortFrom(to.Unmap(), port).String())
	t := Tried{Port: port, Took: time.Since(start), Answer: Open}
	if err == nil {
		return t, c.Close()
	}
	if ctx.Err() != nil {
		return Tried{}, ctx.Err()
	}
	var late net.Error
	switch {
	case isRefused(err):
		t.Answer = Refused
	case isUnreached(err):
		t.Answer = Unreached
	case errors.As(err, &late) && late.Timeout():
		t.Answer = Dropped
	default:
		return Tried{}, err
	}
	return t, nil
}

// TryPorts tries ports of one device one after the other, each in its turn of the budget.
func TryPorts(ctx context.Context, b *Budget, to netip.Addr, ports []uint16, wait time.Duration, each func(Tried)) error {
	for _, p := range ports {
		done, err := b.Take(ctx, to)
		if err != nil {
			return err
		}
		t, err := TryPort(ctx, to, p, wait)
		done()
		if err != nil {
			return err
		}
		each(t)
	}
	return nil
}
