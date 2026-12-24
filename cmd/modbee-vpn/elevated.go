// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/vpn"
)

const (
	// promptTime is how long the system's administrator prompt may stay unanswered.
	promptTime = 5 * time.Minute
	openTime   = 30 * time.Second
	askTime    = 5 * time.Second
	downTime   = 15 * time.Second
)

// elevated is a session on an adapter that a process with administrator rights holds.
type elevated struct {
	name   string
	ch     *channel
	links  chan vpn.Link
	asking sync.Mutex
	once   sync.Once
	// closed: close was called; gone: the process ended the connection; stop lets go of what started the process.
	closed, gone chan struct{}
	stop         context.CancelFunc
}

// starter starts this program again with administrator rights: `prog` with `args`. The channel gives an error when the
// person or the system refused, or when the process ended. The end of `ctx` takes the prompt away.
type starter func(ctx context.Context, prog string, args []string) <-chan error

// openElevated asks the person for administrator rights and has a process with them open the session.
func openElevated(ctx context.Context, s setup, key vpn.Key, start starter) (_ tunnel, err error) {
	dir, prog, err := workplace()
	if err != nil {
		return nil, err
	}
	// The process has read the secret, and runs, by the time it has proved itself.
	defer os.RemoveAll(dir)
	secret := make([]byte, secretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	defer clear(secret)
	file := filepath.Join(dir, "secret")
	if err := writeSecret(file, secret); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	wait, cancel := context.WithTimeout(ctx, promptTime)
	defer cancel()
	started, stop := context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			stop()
		}
	}()
	ended := start(started, prog, []string{"adapter", "--control", l.Addr().String(), "--secret", file})
	type admitted struct {
		ch  *channel
		err error
	}
	in := make(chan admitted, 1)
	go func() {
		ch, err := admitOne(wait, l, secret)
		in <- admitted{ch, err}
	}()
	var a admitted
	select {
	case a = <-in:
	case err := <-ended:
		cancel()
		if a = <-in; a.ch != nil {
			a.ch.c.Close()
		}
		if err == nil {
			err = errors.New("the process for the network adapter ended before it began")
		}
		return nil, err
	}
	switch {
	case ctx.Err() != nil:
		if a.ch != nil {
			a.ch.c.Close()
		}
		return nil, failed(codeCancelled, "The session was closed before it was open.")
	case errors.Is(a.err, context.DeadlineExceeded):
		return nil, failed(codeNeedsAdmin, "Nobody answered the request for administrator rights, which a network adapter needs.")
	case a.err != nil:
		return nil, a.err
	}
	t := &elevated{ch: a.ch, links: make(chan vpn.Link, 1), gone: make(chan struct{}), closed: make(chan struct{}), stop: stop}
	if err := t.open(ctx, s, key); err != nil {
		a.ch.c.Close()
		return nil, err
	}
	return t, nil
}

func (t *elevated) open(ctx context.Context, s setup, key vpn.Key) error {
	stop := context.AfterFunc(ctx, func() { t.ch.c.Close() })
	defer stop()
	if err := t.ch.send(note{Setup: &s, Key: key.String()}); err != nil {
		return err
	}
	_ = t.ch.c.SetReadDeadline(time.Now().Add(openTime))
	var n note
	err := t.ch.receive(&n)
	_ = t.ch.c.SetReadDeadline(time.Time{})
	switch {
	case ctx.Err() != nil:
		return failed(codeCancelled, "The session was closed before it was open.")
	case err != nil:
		return errors.New("the process for the network adapter stopped before the adapter was there")
	case n.Fault != nil:
		return n.Fault
	}
	t.name = n.Opened
	return nil
}

func (t *elevated) adapter() string { return t.name }

func (t *elevated) follow(changed func(up bool)) *fault {
	defer close(t.gone)
	for {
		var n note
		if err := t.ch.receive(&n); err != nil {
			t.ch.c.Close()
			select {
			case <-t.closed:
				return nil
			default:
				return failed(codeAdapter, "The process that holds the network adapter stopped.")
			}
		}
		switch {
		case n.Up != nil:
			changed(*n.Up)
		case n.Link != nil:
			select {
			case t.links <- *n.Link:
			default:
			}
		case n.Fault != nil:
			t.ch.c.Close()
			return n.Fault
		}
	}
}

func (t *elevated) link() (vpn.Link, error) {
	t.asking.Lock()
	defer t.asking.Unlock()
	// An answer that came too late for the question before is not this one's.
	select {
	case <-t.links:
	default:
	}
	stopped := failed(codeAdapter, "The process that holds the network adapter does not answer.")
	if err := t.ch.send(note{Ask: askLink}); err != nil {
		return vpn.Link{}, stopped
	}
	select {
	case l := <-t.links:
		return l, nil
	case <-t.gone:
	case <-time.After(askTime):
	}
	return vpn.Link{}, stopped
}

// close has the process remove the adapter and waits until it has: the connection ends then.
func (t *elevated) close() {
	t.once.Do(func() {
		close(t.closed)
		if t.ch.send(note{Ask: askDown}) == nil {
			select {
			case <-t.gone:
			case <-time.After(downTime):
			}
		}
		t.ch.c.Close()
		t.stop()
	})
}
