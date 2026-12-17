// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
)

// SerialLine is where an IEC 101, 102 or 103 server's line is: a serial port of the gateway (transport serial), a
// serial server the gateway connects to that carries the line's bytes over TCP unchanged (tcp), or a TCP port the
// gateway listens on for a controlling station or its serial server to connect to (listen: one connection at a time;
// another is closed at once, a line has one controlling station). FT 1.2 frames and the link procedures run on it
// either way.
type SerialLine struct {
	iec60870.Line
	// Allow are the addresses or networks that may connect when listening; empty: any.
	Allow []string `json:"allow"`
}

// Listening tells whether the line is a TCP port the gateway listens on.
func (l SerialLine) Listening() bool { return l.Transport == "listen" }

// Check is why the line's settings cannot serve it, or nil.
func (l SerialLine) Check() error {
	if l.Listening() {
		for _, e := range l.Allow {
			if _, err := netip.ParsePrefix(e); err == nil {
				continue
			}
			if _, err := netip.ParseAddr(e); err != nil {
				return fmt.Errorf("%q is not an address or a network", e)
			}
		}
		return nil
	}
	return l.Line.Check()
}

// Where names the line as a person reads it.
func (l SerialLine) Where(port int) string {
	if l.Listening() {
		return fmt.Sprintf("TCP port %d", port)
	}
	return l.Line.String()
}

// allowed tells whether an address is in a list of addresses and networks (an empty list allows any).
func allowed(list []string, addr netip.Addr) bool {
	if len(list) == 0 {
		return true
	}
	addr = addr.Unmap()
	for _, e := range list {
		e = strings.TrimSpace(e)
		if p, err := netip.ParsePrefix(e); err == nil && p.Contains(addr) {
			return true
		}
		if a, err := netip.ParseAddr(e); err == nil && a.Unmap() == addr {
			return true
		}
	}
	return false
}

// Retry is the pause before a line that failed or closed is opened again.
const Retry = 2 * time.Second

// Serve serves the line until ctx ends: serve runs one station on each connection (the port opened, the serial server
// reached, a controlling station accepted) and returns when that station stopped; peer names who is at the other end.
// A line that cannot be opened is tried again every Retry; up tells when a connection starts (true) and ends.
func Serve(ctx context.Context, l SerialLine, port int, serve func(rw io.ReadWriteCloser, peer string), up func(bool, string), fail func(string, ...any)) error {
	if !l.Listening() {
		for ctx.Err() == nil {
			octx, cancel := context.WithTimeout(ctx, 10*time.Second)
			rw, err := l.Line.Open(octx)
			cancel()
			if err != nil {
				fail("%s: %v", l.Line.String(), err)
			} else {
				who := l.Line.String()
				up(true, who)
				run(ctx, rw, func(rw io.ReadWriteCloser) { serve(rw, who) })
				up(false, who)
			}
			select {
			case <-ctx.Done():
			case <-time.After(Retry):
			}
		}
		return nil
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); _ = ln.Close() }()
	var mu sync.Mutex
	busy := false
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			fail("accepting a connection: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		who := c.RemoteAddr().String()
		ap, perr := netip.ParseAddrPort(who)
		if perr != nil || !allowed(l.Allow, ap.Addr()) {
			fail("refused %s: not an allowed controlling station", who)
			_ = c.Close()
			continue
		}
		mu.Lock()
		if busy {
			mu.Unlock()
			fail("refused %s: the line has a controlling station already", who)
			_ = c.Close()
			continue
		}
		busy = true
		mu.Unlock()
		go func() {
			up(true, who)
			run(ctx, c, func(rw io.ReadWriteCloser) { serve(rw, who) })
			up(false, who)
			mu.Lock()
			busy = false
			mu.Unlock()
		}()
	}
}

// run serves one connection, closing it when ctx ends.
func run(ctx context.Context, rw io.ReadWriteCloser, serve func(io.ReadWriteCloser)) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rw.Close()
		case <-done:
		}
	}()
	serve(rw)
	close(done)
	_ = rw.Close()
}

// Runner serves a server's line (Serve) and opens it again when its settings change; it keeps who is on it for the
// status.
type Runner struct {
	changed chan struct{}
	mu      sync.Mutex
	line    SerialLine
	key     string
	port    int
	peer    string
	since   time.Time
	up      bool
}

// NewRunner is a runner of no line yet.
func NewRunner() *Runner { return &Runner{changed: make(chan struct{}, 1)} }

// Set is the line to serve; key names its settings (a new key opens the line again). It tells whether it changed.
func (r *Runner) Set(l SerialLine, key string) bool {
	r.mu.Lock()
	again := r.key != "" && r.key != key
	r.line, r.key = l, key
	r.mu.Unlock()
	if again {
		select {
		case r.changed <- struct{}{}:
		default:
		}
	}
	return again
}

// LineStatus is the line as a server's status shows it: where it is, who is on it since when, and whether the link
// is up (the controlling station reset it).
type LineStatus struct {
	Line   string `json:"line"`
	Peer   string `json:"peer"`
	Since  string `json:"since"`
	LinkUp bool   `json:"linkUp"`
}

// Status is the line now.
func (r *Runner) Status() LineStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := LineStatus{Line: r.line.Where(r.port), Peer: r.peer, LinkUp: r.up}
	if !r.since.IsZero() {
		st.Since = r.since.UTC().Format(time.RFC3339)
	}
	return st
}

// LinkUp records whether the link is up.
func (r *Runner) LinkUp(up bool) {
	r.mu.Lock()
	r.up = up
	r.mu.Unlock()
}

func (r *Runner) onLine(on bool, who string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if on {
		r.peer, r.since = who, time.Now()
		return
	}
	r.peer, r.since, r.up = "", time.Time{}, false
}

// Run serves the line until ctx ends; port is the TCP port of a line the gateway listens on. It returns an error
// only when it cannot listen.
func (r *Runner) Run(ctx context.Context, port int, serve func(rw io.ReadWriteCloser, peer string), fail func(string, ...any)) error {
	r.mu.Lock()
	r.port = port
	r.mu.Unlock()
	for ctx.Err() == nil {
		r.mu.Lock()
		l := r.line
		r.mu.Unlock()
		lctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- Serve(lctx, l, port, serve, r.onLine, fail) }()
		select {
		case err := <-done:
			cancel()
			if err != nil {
				return err
			}
		case <-r.changed:
			cancel()
			<-done
		case <-ctx.Done():
			cancel()
			<-done
		}
	}
	return nil
}
