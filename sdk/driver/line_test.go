// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"
)

// fullLine is a line (`own`: a LineDialer's, else a net.Dialer's it watches) and its device's end, which reads nothing by itself: what fill leaves stays in this end.
func fullLine(t *testing.T, ctx context.Context, own bool) (line net.Conn, device net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	dial := LineDialer(ctx).DialContext
	if !own {
		dial = LineDialer(ctx).NetDialer().DialContext
	}
	if line, err = dial(ctx, "tcp", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if device, err = ln.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { line.Close(); device.Close() })
	return line, device
}

func fill(line net.Conn) {
	b := make([]byte, 1<<16)
	for {
		_ = line.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := line.Write(b); err != nil {
			break
		}
	}
	_ = line.SetWriteDeadline(time.Time{})
}

// A device that says something of its own after a write it has not received yet: the write is still taken back.
func TestALineClosedWithAnythingInItIsReset(t *testing.T) {
	line, device := fullLine(t, context.Background(), true)
	fill(line)
	go func() { _, _ = line.Write([]byte("OPERATE")) }()
	time.Sleep(100 * time.Millisecond)
	_, _ = device.Write([]byte("x")) // a keep-alive
	_, _ = line.Read(make([]byte, 8))
	_ = line.Close()
	time.Sleep(100 * time.Millisecond)
	_ = device.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(device)
	if err == nil || bytes.HasSuffix(got, []byte("OPERATE")) {
		t.Fatalf("the device got %d bytes, %v", len(got), err)
	}
}

func TestALineWithNothingInItIsClosedInOrder(t *testing.T) {
	line, device := fullLine(t, context.Background(), true)
	_ = device.SetDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 8)
	_, _ = line.Write([]byte("write"))
	if _, err := device.Read(b); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	_ = line.Close()
	if _, err := device.Read(b); err != io.EOF {
		t.Fatalf("the device sees %v", err)
	}
}

// The process that wrote is killed with its write in the line.
func TestALineOfAKilledProcessIsReset(t *testing.T) {
	if at := os.Getenv("LINE_TEST_AT"); at != "" {
		line, err := LineDialer(context.Background()).DialContext(context.Background(), "tcp", at)
		if err != nil {
			os.Exit(1)
		}
		fill(line)
		fmt.Println("full")
		time.Sleep(time.Minute)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := exec.Command(os.Args[0], "-test.run=^TestALineOfAKilledProcessIsReset$")
	c.Env = append(os.Environ(), "LINE_TEST_AT="+ln.Addr().String())
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	device, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	_, _ = out.Read(make([]byte, 5))
	_ = c.Process.Kill()
	_ = c.Wait()
	_ = device.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := io.Copy(io.Discard, device); err == nil {
		t.Fatalf("closed in order after %d bytes", n)
	}
}

// What a write leaves in the line keeps it under way: one nobody answered is taken back, one the device took is not.
func TestAWriteIsUnderWayWhileItIsInTheLine(t *testing.T) {
	for _, c := range []struct {
		name string
		got  answer
		off  bool
	}{{"unanswered", silent, false}, {"called off", plain, true}, {"taken", plain, false}} {
		for _, own := range []bool{true, false} {
			t.Run(fmt.Sprint(c.name, " ", own), func(t *testing.T) {
				u := &underWay{}
				line, device := fullLine(t, context.WithValue(context.Background(), linesKey{}, &u.lines), own)
				fill(line)
				ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
				defer cancel()
				leave := u.enter()
				if c.off {
					cancel()
				}
				u.end(ctx, c.got, nil, leave)
				ended := u.ended()
				select {
				case <-ended:
					t.Fatal("ended with the write in the line")
				case <-time.After(time.Second):
				}
				taken := c.got == plain && !c.off
				if taken {
					go func() { _, _ = io.Copy(io.Discard, device) }()
				}
				select {
				case <-ended:
				case <-time.After(6 * time.Second):
					t.Fatal("never ended")
				}
				if _, err := line.Write([]byte("x")); (err == nil) != taken {
					t.Fatalf("the line then says %v", err)
				}
			})
		}
	}
}

// Whatever the driver answers to a write that was called off, it is under way until its time is up; one never sent is not.
func TestAWriteCalledOffIsUnderWayUntilItsTimeIsUp(t *testing.T) {
	gone := errors.New("gone")
	for _, c := range []struct {
		name string
		err  error
		now  bool
	}{{"answered with a status", nil, false}, {"failed", gone, false}, {"never sent", NeverSent(gone), true}} {
		u := &underWay{}
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		leave := u.enter()
		cancel()
		began := time.Now()
		u.end(ctx, plain, c.err, leave)
		<-u.ended()
		if took := time.Since(began); (took < 100*time.Millisecond) != c.now || took > time.Second {
			t.Errorf("%s: ended after %s", c.name, took)
		}
	}
}
