// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// note is a message between the client and the adapter process; one field of it is set.
type note struct {
	// From the client: the one session, with its key; then questions.
	Setup *setup `json:"setup,omitempty"`
	Key   string `json:"key,omitempty"`
	Ask   string `json:"ask,omitempty"`
	// From the adapter process.
	Opened string    `json:"opened,omitempty"`
	Fault  *fault    `json:"fault,omitempty"`
	Up     *bool     `json:"up,omitempty"`
	Link   *vpn.Link `json:"link,omitempty"`
}

const (
	askLink = "link"
	askDown = "down"
)

// runAdapter is the process with administrator rights: it proves itself to the client that started it, takes one
// session from it, and removes the adapter and ends when the client says so or is gone.
func runAdapter(args []string) int {
	fs := flag.NewFlagSet("adapter", flag.ContinueOnError)
	control := fs.String("control", "", "where the client that started this listens, on this computer")
	file := fs.String("secret", "", "the file with the secret the two share")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := holdAdapter(*control, *file, openAdapter); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func holdAdapter(control, file string, open func(vpn.ClientConfig) (tunnel, error)) error {
	at, err := netip.ParseAddrPort(control)
	if err != nil || at.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return errors.New("modbee-vpn adapter is started by modbee-vpn client")
	}
	secret, err := readSecret(file)
	if err != nil {
		return err
	}
	c, err := net.DialTimeout("tcp4", at.String(), proofTime)
	if err != nil {
		return err
	}
	defer c.Close()
	ch, err := prove(c, secret)
	clear(secret)
	if err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(proofTime))
	var n note
	if err := ch.receive(&n); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Time{})
	t, err := openNote(n, open)
	if err != nil {
		return ch.send(note{Fault: faultOf(err, codeFailed)})
	}
	defer t.close()
	if err := ch.send(note{Opened: t.adapter()}); err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		if _, ok := <-sig; ok {
			c.Close()
		}
	}()
	go func() {
		if f := t.follow(func(up bool) { _ = ch.send(note{Up: &up}) }); f != nil {
			_ = ch.send(note{Fault: f})
			c.Close()
		}
	}()
	for {
		var n note
		if err := ch.receive(&n); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) {
				return nil
			}
			return err
		}
		switch {
		case n.Ask == askLink:
			l, err := t.link()
			if err != nil {
				return err
			}
			if err := ch.send(note{Link: &l}); err != nil {
				return err
			}
		case n.Ask == askDown:
			// The client reads the end of the connection as the word that everything is removed.
			return nil
		default:
			return errors.New("the client asked for something else than it may")
		}
	}
}

// openNote opens the session a client gave, every field checked here again: this process has the rights, not the client.
func openNote(n note, open func(vpn.ClientConfig) (tunnel, error)) (tunnel, error) {
	if n.Setup == nil {
		return nil, errors.New("the client gave no session")
	}
	key, err := vpn.ParseKey(n.Key)
	if err != nil {
		return nil, err
	}
	// The client looked the server's name up: this process asks no name server.
	if _, err := netip.ParseAddrPort(n.Setup.Server); err != nil {
		return nil, errors.New("the VPN server is not given as an address")
	}
	c, err := n.Setup.config(key)
	if err != nil {
		return nil, err
	}
	return open(c)
}
