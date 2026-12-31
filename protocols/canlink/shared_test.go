// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canlink

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/slcan"
)

// device is an slcan adapter that one side at a time has open.
type device struct {
	dials, open atomic.Int32
	sent        chan canbus.Frame
	end         chan net.Conn
}

func (d *device) serve(c net.Conn) {
	defer d.open.Add(-1)
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\r')
		if err != nil {
			return
		}
		var f canbus.Frame
		if ok, err := slcan.ParseFrame([]byte(strings.TrimSuffix(line, "\r")), &f); ok && err == nil {
			d.sent <- f
		}
		_, _ = c.Write([]byte("\r"))
	}
}

func shared(t *testing.T) *device {
	d := &device{sent: make(chan canbus.Frame, 8), end: make(chan net.Conn, 8)}
	saved := Transports
	t.Cleanup(func() { Transports = saved })
	Transports.TCP = func(context.Context, string) (net.Conn, error) {
		for i := 0; i < 100 && d.open.Load() > 0; i++ {
			time.Sleep(10 * time.Millisecond) // the device sees the end of the one before
		}
		if d.open.Add(1) > 1 {
			d.open.Add(-1)
			return nil, errors.New("somebody has it open")
		}
		d.dials.Add(1)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer l.Close()
		near, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			return nil, err
		}
		far, err := l.Accept()
		if err != nil {
			return nil, err
		}
		go d.serve(far)
		d.end <- far
		return near, nil
	}
	return d
}

func behind(bitrate int) Link {
	return Link{Transport: "tcp", Host: "10.0.0.5", Port: 4001, Bitrate: bitrate}
}

func next(t *testing.T, p canbus.Transport) canbus.Frame {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	var f canbus.Frame
	if err := p.Receive(ctx, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAnAdapterIsShared(t *testing.T) {
	d := shared(t)
	a, err := Open(t.Context(), behind(250000), "classic", false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(t.Context(), behind(0), "classic", false)
	if err != nil {
		t.Fatalf("beside the one that is open: %v", err)
	}
	far := <-d.end
	if _, err := Open(t.Context(), behind(500000), "classic", false); err == nil || !strings.Contains(err.Error(), "open at 250000 bit/s, not 500000") {
		t.Errorf("another bitrate: %v", err)
	}
	f, _ := canbus.NewStandard(0x123, []byte{1, 2})
	if err := a.Send(t.Context(), &f); err != nil {
		t.Fatal(err)
	}
	if got := <-d.sent; got.ID != 0x123 {
		t.Errorf("on the bus: %v", got)
	}
	if got := next(t, b); got.ID != 0x123 || got.Timestamp.IsZero() {
		t.Errorf("what one sends, the other gets: %v", got)
	}
	if _, err := far.Write([]byte("t4561AA\r")); err != nil {
		t.Fatal(err)
	}
	// The one that sent 0x123 does not get it back: the bus's frame is its first.
	for _, p := range []canbus.Transport{a, b} {
		if got := next(t, p); got.ID != 0x456 {
			t.Errorf("from the bus: %v", got)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(t.Context(), &f); err != nil {
		t.Errorf("after the other closed: %v", err)
	}
	if err := a.Send(t.Context(), &f); !errors.Is(err, canbus.ErrClosed) {
		t.Errorf("after its own close: %v", err)
	}
	_ = b.Close()
	c, err := Open(t.Context(), behind(500000), "classic", false)
	if err != nil || d.dials.Load() != 2 {
		t.Fatalf("opened again after everybody left: %v, %d dials", err, d.dials.Load())
	}
	_ = c.Close()
	if len(adapters.open) != 0 {
		t.Errorf("%d adapters are kept", len(adapters.open))
	}
}

func TestASharedAdapterThatGoesAway(t *testing.T) {
	d := shared(t)
	a, err := Open(t.Context(), behind(0), "classic", false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(t.Context(), behind(0), "classic", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = (<-d.end).Close()
	for _, p := range []canbus.Transport{a, b} {
		var f canbus.Frame
		if err := p.Receive(t.Context(), &f); !errors.Is(err, canbus.ErrInterfaceDown) {
			t.Errorf("each is told: %v", err)
		}
	}
	// The first to come back opens it again, while the other has not closed its lost port yet.
	_ = a.Close()
	c, err := Open(t.Context(), behind(0), "classic", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	var f canbus.Frame
	if err := b.Receive(t.Context(), &f); err == nil {
		t.Error("a lost port has frames")
	}
	if _, err := (<-d.end).Write([]byte("t4561AA\r")); err != nil {
		t.Fatal(err)
	}
	if got := next(t, c); got.ID != 0x456 {
		t.Errorf("%v", got)
	}
	_ = c.Close()
}

func TestAnAdapterThatOnlyListens(t *testing.T) {
	shared(t)
	a, err := Open(t.Context(), behind(0), "classic", true)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := Open(t.Context(), behind(0), "classic", false); err == nil || !strings.Contains(err.Error(), "listen only") {
		t.Errorf("%v", err)
	}
}
