// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package doip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const vin = "WVWZZZ1JZ3W386752"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// echo answers each question with 40 more in its first byte.
func echo(ctx context.Context, t *Tester) {
	for {
		q, err := t.Receive(ctx)
		if err != nil {
			return
		}
		a := bytes.Clone(q.Data)
		a[0] += 0x40
		_ = t.Send(ctx, a)
	}
}

func vehicle(t *testing.T, change func(*ServerConfig)) *Server {
	t.Helper()
	cfg := ServerConfig{Unit: 0x1001, VIN: vin, Testers: 2, Serve: echo, Refused: func(who, why string) { t.Logf("refused %s: %s", who, why) }}
	if change != nil {
		change(&cfg)
	}
	s, err := Listen(cfg)
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func endpoint(t *testing.T, port int, tester string) Endpoint {
	t.Helper()
	e := Endpoint{Host: "127.0.0.1", Port: port, Tester: tester}
	must(t, e.Check())
	return e
}

func dialled(t *testing.T, e Endpoint) *Client {
	t.Helper()
	c, err := Dial(t.Context(), e)
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func ask(t *testing.T, l *Link, q ...byte) []byte {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	must(t, l.Send(ctx, q))
	a, err := l.Receive(ctx)
	must(t, err)
	return a
}

func TestATesterAsksTheVehicle(t *testing.T) {
	var on atomic.Int32
	s := vehicle(t, func(c *ServerConfig) {
		c.Joined, c.Left = func(*Tester) { on.Add(1) }, func(*Tester) { on.Add(-1) }
	})
	e := endpoint(t, s.Port(), "")
	c := dialled(t, e)
	if c.Entity() != 0x1001 {
		t.Fatalf("entity %04X", c.Entity())
	}
	l := c.Link(0x1001)
	long := append([]byte{0x22}, bytes.Repeat([]byte{7}, 100_000)...)
	if a := ask(t, l, long...); a[0] != 0x62 || len(a) != len(long) {
		t.Fatalf("% X… (%d)", a[:4], len(a))
	}
	if err := c.Link(0x1002).Send(t.Context(), []byte{0x3E, 0}); !errors.Is(err, ErrNoUnit) {
		t.Fatalf("a control unit it does not have: %v", err)
	}
	all := c.Link(Everybody)
	must(t, all.Send(t.Context(), []byte{0x3E, 0}))
	if a, err := all.Next(t.Context()); err != nil || a.From != 0x1001 || a.Data[0] != 0x7E {
		t.Fatalf("%+v %v", a, err)
	}
	// A browse beside it is on the same connection, which stays when the browse is over.
	beside := dialled(t, e)
	if a := ask(t, beside.Link(0x1001), 0x22, 1); a[0] != 0x62 || on.Load() != 1 {
		t.Fatalf("% X, %d connections", a, on.Load())
	}
	_ = beside.Close()
	for { // what the others' questions brought
		if _, err := l.Next(cancelled()); err != nil {
			break
		}
	}
	if a := ask(t, l, 0x10, 3); a[0] != 0x50 {
		t.Fatalf("% X", a)
	}
	_ = c.Close()
	<-c.Done()
	if err := l.Send(t.Context(), []byte{0x3E, 0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("after Close: %v", err)
	}
	for end := time.Now().Add(5 * time.Second); on.Load() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the vehicle still has the tester")
		}
	}
}

func cancelled() context.Context {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	return ctx
}

func TestAnAnswerLateIsThereAndTheOldestGoes(t *testing.T) {
	l := &Link{answers: make(chan Answer, 2), w: &wire{done: make(chan struct{})}}
	for i := range 3 {
		l.put(Answer{Data: []byte{byte(i)}})
	}
	for _, want := range []byte{1, 2} {
		if b, err := l.Receive(cancelled()); err != nil || b[0] != want {
			t.Fatalf("% X %v, want %d", b, err, want)
		}
	}
	if _, err := l.Receive(cancelled()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTheVehicleTakesSoManyTesters(t *testing.T) {
	s := vehicle(t, nil)
	a := dialled(t, endpoint(t, s.Port(), "0E80"))
	dialled(t, endpoint(t, s.Port(), "0E81"))
	if _, err := Dial(t.Context(), endpoint(t, s.Port(), "0E82")); err == nil || !strings.Contains(err.Error(), "as many testers") {
		t.Fatal(err)
	}
	if _, err := Dial(t.Context(), endpoint(t, s.Port(), "1234")); err == nil || !strings.Contains(err.Error(), "1234") {
		t.Fatal(err)
	}
	// One that is gone without a word makes room for the next.
	raw, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(s.Port())))
	must(t, err)
	defer raw.Close()
	_ = a.Close()
	time.Sleep(50 * time.Millisecond)
	_, err = raw.Write(message(version2019, msgActivate, two(0x0E90), []byte{0, 0, 0, 0, 0}))
	must(t, err)
	if v, kind, b, err := receive(raw, MaxMessage); err != nil || v != version2019 || kind != msgActivated || b[4] != 0x10 {
		t.Fatalf("%d %04X % X %v", v, kind, b, err)
	}
	c := dialled(t, endpoint(t, s.Port(), "0E91"))
	if got := ask(t, c.Link(0x1001), 0x3E, 0); got[0] != 0x7E {
		t.Fatalf("% X", got)
	}
	// Two testers with one address: the one that is there keeps it.
	other, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(s.Port())))
	must(t, err)
	defer other.Close()
	_, _ = other.Write(message(version2012, msgActivate, two(0x0E91), []byte{0, 0, 0, 0, 0}))
	if _, _, b, err := receive(other, MaxMessage); err != nil || b[4] != 0x03 {
		t.Fatalf("% X %v", b, err)
	}
}

func itoa(n int) string {
	return netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(n)).String()[len("0.0.0.0:"):]
}

func TestWhoMayNotAsk(t *testing.T) {
	s := vehicle(t, func(c *ServerConfig) { c.Allow = func(netip.Addr) bool { return false } })
	if _, err := Dial(t.Context(), endpoint(t, s.Port(), "")); err == nil {
		t.Fatal("let in")
	}
	if got, err := find(t.Context(), 200*time.Millisecond, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: s.Port()}}); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestTheNetworkIsAskedWhoIsThere(t *testing.T) {
	s := vehicle(t, nil)
	to := []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: s.Port()}}
	got, err := find(t.Context(), 300*time.Millisecond, append(to, to...))
	if err != nil || len(got) != 1 || got[0].VIN != vin || got[0].Entity != 0x1001 || got[0].Host != "127.0.0.1" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, c := range []struct {
		ask, want []byte
		kind      uint16
	}{
		{message(version2012, msgIdentifyVIN, []byte(vin)), nil, msgVehicle},
		{message(version2012, msgIdentifyEID, s.eid[:]), nil, msgVehicle},
		{message(version2012, msgStatus), []byte{1, 2, 0, 0, 0x10, 0, 0}, msgStatusIs},
		{message(version2019, msgPower), []byte{1}, msgPowerIs},
		{message(version2012, 0x7777), []byte{badType}, msgRefused},
		{[]byte{2, 2, 0, 1, 0, 0, 0, 0}, []byte{badPattern}, msgRefused},
		{message(version2012, msgIdentify)[:8:8], nil, msgVehicle},
		{append(message(version2012, msgIdentify), 1), []byte{badLength}, msgRefused},
	} {
		kind, b := s.told(c.ask)
		if kind != c.kind || c.want != nil && !bytes.Equal(b, c.want) {
			t.Errorf("% X: %04X % X", c.ask, kind, b)
		}
	}
	if kind, b := s.told(message(version2012, msgIdentifyVIN, []byte("WVWZZZ1JZ3W386753"))); b != nil {
		t.Errorf("another vehicle's number is answered: %04X % X", kind, b)
	}
}

// A vehicle of the newer edition alone, that asks whether the tester is there, loses it, and does not take a message.
func TestAVehicleOfItsOwnKind(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer ln.Close()
	ended := make(chan error, 1)
	go func() {
		first, err := ln.Accept()
		if err != nil {
			ended <- err
			return
		}
		_, _, _, _ = receive(first, MaxMessage)
		_, _ = first.Write(message(version2019, msgRefused, []byte{badPattern}))
		_ = first.Close()
		nc, err := ln.Accept()
		if err != nil {
			ended <- err
			return
		}
		defer nc.Close()
		v, _, _, _ := receive(nc, MaxMessage)
		_, _ = nc.Write(message(v, msgAlive))
		if _, kind, b, _ := receive(nc, MaxMessage); kind != msgAliveYes || binary.BigEndian.Uint16(b) != 0x0E80 {
			ended <- errors.New("it does not say that it is there")
			return
		}
		_, _ = nc.Write(message(v, msgActivated, two(0x0E80), two(0x0010), []byte{0x10, 0, 0, 0, 0}))
		_, _, _, _ = receive(nc, MaxMessage)
		_, _ = nc.Write(message(v, msgNotTaken, two(0x1001), two(0x0E80), []byte{8}))
		ended <- nil
	}()
	c := dialled(t, endpoint(t, ln.Addr().(*net.TCPAddr).Port, ""))
	if c.w.version != version2019 || c.Entity() != 0x10 {
		t.Fatalf("version %d, entity %04X", c.w.version, c.Entity())
	}
	if err := c.Link(0x1001).Send(t.Context(), []byte{0x3E, 0}); err == nil || !strings.Contains(err.Error(), "reason 08") {
		t.Fatal(err)
	}
	must(t, <-ended)
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the connection is not told")
	}
	if err := c.Err(); err == nil || !strings.Contains(err.Error(), "ended the connection") {
		t.Fatal(err)
	}
}

func TestSettingsThatDoNotHold(t *testing.T) {
	for want, e := range map[string]Endpoint{
		"address is not set": {}, "1 to 65535": {Host: "h", Port: 70000}, "four hexadecimal digits": {Host: "h", Tester: "E80"},
		"0 to 255": {Host: "h", Activation: 256}, "not a PEM": {Host: "h", TLS: true, CaPem: "x"}, "certificate and key": {Host: "h", TLS: true, CertPem: "x"},
	} {
		if err := e.Check(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	e := Endpoint{Host: " h ", TLS: true}
	if must(t, e.Check()); e.Address() != "h:3496" || e.tester != 0x0E80 {
		t.Errorf("%s %04X", e.Address(), e.tester)
	}
}

func FuzzWhatTheNetworkSays(f *testing.F) {
	f.Add(message(version2012, msgIdentify))
	f.Add(message(version2012, msgVehicle, make([]byte, 33)))
	s := &Server{cfg: ServerConfig{Unit: 1, Testers: 1}, sockets: map[*Tester]struct{}{}}
	f.Fuzz(func(_ *testing.T, b []byte) {
		_, _ = vehicleOf(b)
		_, _ = s.told(b)
		_, _, _, _ = receive(bytes.NewReader(b), MaxMessage)
	})
}

// Who does not say who it is has two seconds, however much else it says.
func TestAConnectionThatIsNotATestersEnds(t *testing.T) {
	s := vehicle(t, nil)
	nc, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(s.Port())))
	must(t, err)
	defer nc.Close()
	began := time.Now()
	for time.Since(began) < 2*quietAtFirst {
		if _, err := nc.Write(message(version2012, msgAliveYes, two(0x0E80))); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("it is still connected")
}

func TestTheUsualPortsAreFound(t *testing.T) {
	for _, port := range []int{Port, TLSPort} {
		s, err := Listen(ServerConfig{Port: port, Unit: 0x1001, Testers: 1, Serve: echo})
		if err != nil {
			t.Skipf("something is on a port of the standard's: %v", err)
		}
		got, err := find(t.Context(), 300*time.Millisecond, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: Port}})
		if err != nil || len(got) != 1 || got[0].Entity != 0x1001 {
			t.Errorf("on %d: %+v, %v", port, got, err)
		}
		must(t, s.Close())
	}
}
