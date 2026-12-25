// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestTryPort(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(c) // ends when it was closed properly
		got <- b
	}()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	if r, err := TryPort(context.Background(), addr("127.0.0.1"), port, time.Second); err != nil || r.Answer != Open {
		t.Fatalf("%+v %v", r, err)
	}
	select {
	case b := <-got:
		if len(b) != 0 {
			t.Fatalf("%d bytes were sent to the device", len(b))
		}
	case <-time.After(time.Second):
		t.Fatal("the connection was not given back")
	}
	l.Close()
	if r, err := TryPort(context.Background(), addr("127.0.0.1"), port, time.Second); err != nil || r.Answer != Refused {
		t.Fatalf("%+v %v", r, err)
	}
}
