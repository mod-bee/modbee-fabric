// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func secrets() (a, b []byte) {
	return bytes.Repeat([]byte{7}, secretBytes), bytes.Repeat([]byte{8}, secretBytes)
}

func listening(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func dial(t *testing.T, l net.Listener) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// tape records what one side of a connection wrote.
type tape struct {
	net.Conn
	wrote *bytes.Buffer
}

func (t tape) Write(b []byte) (int, error) { t.wrote.Write(b); return t.Conn.Write(b) }

func TestOnlyTheOneWhoKnowsTheSecretIsLetIn(t *testing.T) {
	right, wrong := secrets()
	l := listening(t)
	type result struct {
		ch  *channel
		err error
	}
	in := make(chan result, 1)
	go func() {
		ch, err := admitOne(context.Background(), l, right)
		in <- result{ch, err}
	}()
	// A silent stranger holds nobody up.
	dial(t, l)
	if _, err := prove(dial(t, l), wrong); err == nil {
		t.Fatal("a wrong secret was let in")
	}
	// One who only repeats: its proof is made up.
	c := dial(t, l)
	_, _ = c.Write(make([]byte, nonceBytes+32))
	if b, _ := io.ReadAll(c); len(b) > nonceBytes+32 {
		t.Fatal("a made-up proof was answered")
	}
	select {
	case <-in:
		t.Fatal("a stranger was let in")
	default:
	}
	first := &bytes.Buffer{}
	mine, err := prove(tape{dial(t, l), first}, right)
	if err != nil {
		t.Fatal(err)
	}
	r := <-in
	if r.err != nil {
		t.Fatal(r.err)
	}
	if err := r.ch.send(note{Key: "the session's key"}); err != nil {
		t.Fatal(err)
	}
	var n note
	if err := mine.receive(&n); err != nil || n.Key != "the session's key" {
		t.Fatalf("%+v %v", n, err)
	}
	if c, err := net.Dial("tcp4", l.Addr().String()); err == nil {
		c.Close()
		t.Error("a second one could connect after the first was let in")
	}

	// What the right one said, said again to the next session with the same secret.
	l = listening(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		c, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write(first.Bytes())
		_, _ = io.Copy(io.Discard, c)
	}()
	if _, err := admitOne(ctx, l, right); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a replay was let in: %v", err)
	}
}

func TestTheAdapterProcessTrustsNoOtherClient(t *testing.T) {
	right, wrong := secrets()
	for name, other := range map[string]func(net.Conn){
		"a wrong secret": func(c net.Conn) { _, _ = admit(c, wrong) },
		"its own words back": func(c net.Conn) {
			b := make([]byte, nonceBytes)
			_, _ = io.ReadFull(c, b)
			_, _ = c.Write(append(b, proof(wrong, "client", append(b, b...))...))
		},
		"silence and the end": func(c net.Conn) {},
	} {
		l := listening(t)
		go func() {
			if c, err := l.Accept(); err == nil {
				other(c)
				c.Close()
			}
		}()
		if _, err := prove(dial(t, l), right); !errors.Is(err, errStranger) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWhatIsSaidIsSealed(t *testing.T) {
	right, _ := secrets()
	a, b := net.Pipe()
	wire := &bytes.Buffer{}
	got := make(chan *channel, 1)
	go func() { ch, _ := admit(tape{a, wire}, right); got <- ch }()
	adapter, err := prove(b, right)
	if err != nil {
		t.Fatal(err)
	}
	client := <-got
	wire.Reset()
	go func() { _ = client.send(note{Key: "PRIVATE"}) }()
	var n note
	if err := adapter.receive(&n); err != nil || n.Key != "PRIVATE" {
		t.Fatal(err)
	}
	if bytes.Contains(wire.Bytes(), []byte("PRIVATE")) {
		t.Error("the key crossed the loopback in the open")
	}
	// The same message a second time is not taken.
	again := bytes.Clone(wire.Bytes())
	go func() { _, _ = a.Write(again) }()
	if err := adapter.receive(&n); !errors.Is(err, errStranger) {
		t.Errorf("a message said twice: %v", err)
	}
}

func TestTheSecretsFile(t *testing.T) {
	dir := t.TempDir()
	want, _ := secrets()
	file := filepath.Join(dir, "secret")
	if err := writeSecret(file, want); err != nil {
		t.Fatal(err)
	}
	if err := writeSecret(file, want); err == nil {
		t.Error("a file that was there already was written over")
	}
	if got, err := readSecret(file); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%v %v", got, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(dir, "link")
	_ = os.Symlink(file, link)
	if _, err := readSecret(link); err == nil {
		t.Error("a link was followed")
	}
	t.Setenv("PKEXEC_UID", "12345678")
	if _, err := readSecret(file); err == nil {
		t.Error("another user's file was taken")
	}
	t.Setenv("PKEXEC_UID", "")
	_ = os.Chmod(file, 0o644)
	if _, err := readSecret(file); err == nil {
		t.Error("a file everybody can read was taken")
	}
}
