// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsline

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// frame is one of AMS/TCP: from a port to a port, a command with its flags, and data.
func frame(to, from, cmd, flags uint16, data string) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{0, 0}, uint32(amsHeader+len(data)))
	b = binary.LittleEndian.AppendUint16(append(b, 1, 1, 1, 1, 1, 1), to)
	b = binary.LittleEndian.AppendUint16(append(b, 2, 2, 2, 2, 2, 2), from)
	b = binary.LittleEndian.AppendUint16(b, cmd)
	b = binary.LittleEndian.AppendUint16(b, flags)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	return append(append(b, 0, 0, 0, 0, 7, 0, 0, 0), data...)
}

func pair(t *testing.T) (a, b net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if a, err = net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if b, err = ln.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = a.Close(), b.Close() })
	return a, b
}

func read(t *testing.T, r io.Reader, want []byte) {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%v\n%x, not\n%x", err, got, want)
	}
}

func TestRequestsGoToTheServerAndTheRestToTheClient(t *testing.T) {
	mine, controller := pair(t)
	up, server := pair(t)
	line := Both(mine).(*both)
	line.reach = func(context.Context) (net.Conn, error) { return up, nil }
	defer line.Close()

	answer, notice, other := frame(33000, 851, 9, 5, "answer"), frame(33000, 851, 8, 4, "sample"), []byte{2, 16, 3, 0, 0, 0, 'x', 'y', 'z'}
	ask, big := frame(851, 350, 9, 4, "ask"), frame(851, 350, 3, 4, string(make([]byte, 200_000)))
	all := slicesOf(ask, answer, big, notice, other, ask, answer)
	go func() {
		for len(all) > 0 { // as a network brings it: in any parts
			n := min(len(all), 1+len(all)%977)
			_, _ = controller.Write(all[:n])
			all = all[n:]
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		read(t, server, slicesOf(ask, big, ask))
	}()
	read(t, line, slicesOf(answer, notice, other, answer))
	<-done

	// What both sides send stays whole, however the client writes its frames.
	const each = 300
	go func() {
		for range each {
			f := frame(851, 33000, 9, 4, "from the client")
			for _, part := range [][]byte{f[:3], f[3:6], f[6:20], f[20:]} {
				_, _ = line.Write(part)
			}
		}
	}()
	go func() {
		for range each {
			_, _ = server.Write(frame(350, 851, 9, 5, "from the server"))
		}
	}()
	count := map[string]int{}
	for range 2 * each {
		head := make([]byte, 6)
		if _, err := io.ReadFull(controller, head); err != nil || head[0] != 0 {
			t.Fatalf("%x, %v", head, err)
		}
		b := make([]byte, binary.LittleEndian.Uint32(head[2:]))
		if _, err := io.ReadFull(controller, b); err != nil {
			t.Fatal(err)
		}
		count[string(b[32:])]++
	}
	if count["from the client"] != each || count["from the server"] != each {
		t.Errorf("%v", count)
	}
	_ = line.Close()
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := server.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the server's side after the line's end: %v", err)
	}
}

func TestWithoutAServerARequestIsRefused(t *testing.T) {
	mine, controller := pair(t)
	line := Both(mine).(*both)
	line.reach = func(context.Context) (net.Conn, error) { return nil, errors.New("off") }
	defer line.Close()
	go func() { _, _ = io.Copy(io.Discard, line) }()
	_, _ = controller.Write(frame(851, 350, 9, 4, "ask"))
	want := frame(350, 851, 9, 5, "")
	copy(want[6:12], []byte{2, 2, 2, 2, 2, 2})
	copy(want[14:20], []byte{1, 1, 1, 1, 1, 1})
	want[30] = noSuchPort
	read(t, controller, want)
}

func TestOnlyThisMachineSpeaksForAnother(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := Listen(ln, 300*time.Millisecond)
	defer l.Close()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	silent := dial()
	plain := dial()
	_, _ = plain.Write([]byte{0, 0, 1, 2})
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	read(t, c, []byte{0, 0, 1, 2})
	if c.RemoteAddr().String() != plain.LocalAddr().String() {
		t.Errorf("a client of this machine is %v", c.RemoteAddr())
	}
	line, _ := pair(t)
	got := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		got <- c
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	up, err := introduce(ctx, line)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if c = <-got; c.RemoteAddr().String() != line.RemoteAddr().String() {
		t.Errorf("introduced as %v, not %v", c.RemoteAddr(), line.RemoteAddr())
	}
	_ = silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := silent.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("one that says nothing: %v", err)
	}
	_ = l.Close()
	if _, err := l.Accept(); err == nil {
		t.Error("accepts after its end")
	}
}

func slicesOf(all ...[]byte) []byte { return bytes.Join(all, nil) }
