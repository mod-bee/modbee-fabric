// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939bus

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
)

// net is a network of nodes in memory, in time of its own.
type network struct {
	t  *testing.T
	vb *virtual.Bus
}

type heard struct {
	mu  sync.Mutex
	all []Message
}

func (h *heard) of(pgn uint32) []Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Message
	for _, m := range h.all {
		if m.PGN == pgn {
			out = append(out, m)
		}
	}
	return out
}

func (h *heard) take(m Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.all = append(h.all, m)
}

func inTime(t *testing.T, f func(t *testing.T, w *network)) {
	synctest.Test(t, func(t *testing.T) {
		w := &network{t: t, vb: virtual.New(virtual.Config{})}
		defer w.vb.Close()
		f(t, w)
	})
}

// deaf is a way to the bus that can stop sending, as a controller does whose queue is full.
type deaf struct {
	canbus.Transport
	on atomic.Bool
}

func (d *deaf) Send(ctx context.Context, f *canbus.Frame) error {
	if d.on.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return d.Transport.Send(ctx, f)
}

func (w *network) bus() *canbus.Bus {
	b, _ := w.busThatStops()
	return b
}

func (w *network) busThatStops() (*canbus.Bus, *deaf) {
	w.t.Helper()
	p, err := w.vb.Open(virtual.WithBlocking()) // a bus has a speed: nobody misses a frame for want of time
	if err != nil {
		w.t.Fatal(err)
	}
	d := &deaf{Transport: p}
	b, err := canbus.NewBus(d)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = b.Close() })
	return b, d
}

func (w *network) try(cfg Config) (*Node, *heard, error) {
	w.t.Helper()
	h := &heard{}
	cfg.OnMessage = h.take
	n, err := Start(w.t.Context(), w.bus(), cfg)
	if err == nil {
		w.t.Cleanup(n.Close)
	}
	return n, h, err
}

func (w *network) node(cfg Config) (*Node, *heard) {
	w.t.Helper()
	n, h, err := w.try(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	return n, h
}

func name(t *testing.T, number uint32, arbitrary bool) Name {
	t.Helper()
	n, err := Identity{Arbitrary: arbitrary, Function: 0xFF, Manufacturer: 0x7FF, IdentityNumber: number}.Name()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func at(t *testing.T, n *Node, want uint8) {
	t.Helper()
	if a, err := n.Address(); err != nil || a != want {
		t.Errorf("address %d, %v; want %d", a, err, want)
	}
}

func long(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

func TestIdentifiers(t *testing.T) {
	// The engine's first controller (EEC1), and a request to address 0 from a service tool.
	for id, want := range map[uint32]Message{
		0x0CF00400: {Priority: 3, PGN: 61444, Dst: Broadcast, Src: 0},
		0x18EA00F9: {Priority: 6, PGN: PGNRequest, Dst: 0, Src: 249},
		0x18FEE527: {Priority: 6, PGN: 65253, Dst: Broadcast, Src: 0x27},
		0x1DEF0102: {Priority: 7, PGN: 0x1EF00, Dst: 1, Src: 2},
	} {
		p, pgn, dst, src := split(id)
		if p != want.Priority || pgn != want.PGN || dst != want.Dst || src != want.Src || join(p, pgn, dst, src) != id {
			t.Errorf("%X: %d %d %d %d", id, p, pgn, dst, src)
		}
	}
	if ValidPGN(0xEF01) || !ValidPGN(0xEF00) || !ValidPGN(0xFECA) || ValidPGN(0x40000) {
		t.Error("which numbers are a group's")
	}
	i := Identity{Arbitrary: true, IndustryGroup: 5, SystemInstance: 9, System: 77, Function: 130, FuncInstance: 17, ECUInstance: 3, Manufacturer: 1234, IdentityNumber: 987654}
	n, err := i.Name()
	if err != nil || n.Identity() != i {
		t.Errorf("%+v, %v", n.Identity(), err)
	}
	if _, err := (Identity{Manufacturer: 2048}).Name(); err == nil {
		t.Error("a manufacturer code past its field was taken")
	}
}

func TestTheLowerNameKeepsAnAddress(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		high, _ := w.node(Config{Name: name(t, 20, true), Address: 40})
		at(t, high, 40)
		low, _ := w.node(Config{Name: name(t, 10, false) &^ (1 << 63), Address: 40})
		time.Sleep(time.Second)
		at(t, low, 40)
		at(t, high, 128) // it may choose, and takes a free one
		// One that comes later and may not choose has none, and says whose it is.
		_, _, err := w.try(Config{Name: name(t, 30, false), Address: 40})
		if !errors.Is(err, ErrNoAddress) || !strings.Contains(err.Error(), "address 40") {
			t.Errorf("a third one: %v", err)
		}
		var seen []uint8
		for _, p := range low.Peers() {
			if p.Claimed {
				seen = append(seen, p.Address)
			}
		}
		if !bytes.Equal(seen, []byte{128}) {
			t.Errorf("who is there: %v", seen)
		}
	})
}

func TestANodeThatLosesItsAddressSendsNothing(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		n, _ := w.node(Config{Name: name(t, 20, false), Address: 40})
		w.node(Config{Name: name(t, 10, false), Address: 40})
		time.Sleep(time.Second)
		if err := n.Send(t.Context(), Message{PGN: 61444, Priority: 3, Dst: Broadcast, Data: long(8)}); !errors.Is(err, ErrNoAddress) {
			t.Errorf("sent: %v", err)
		}
	})
}

func TestAClaimThatWasNotSentIsSentAgain(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		b, d := w.busThatStops()
		n, err := Start(t.Context(), b, Config{Name: name(t, 1, false), Address: 40})
		if err != nil {
			t.Fatal(err)
		}
		defer n.Close()
		d.on.Store(true)
		other, _ := w.node(Config{Name: name(t, 2, false), Address: 40}) // nobody says that it is taken
		time.Sleep(5 * time.Second)
		if _, err := n.Address(); err == nil || errors.Is(err, ErrNoAddress) || !strings.Contains(err.Error(), "could not be claimed") {
			t.Errorf("while the bus takes nothing: %v", err)
		}
		d.on.Store(false)
		time.Sleep(2 * time.Second)
		at(t, n, 40)
		if _, err := other.Address(); !errors.Is(err, ErrNoAddress) {
			t.Errorf("the other did not give way: %v", err)
		}
	})
}

func TestAnAnswerOnItsWayIsNotSentTwice(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		a, h := w.node(Config{Name: name(t, 1, false), Address: 1})
		w.node(Config{Name: name(t, 2, false), Address: 2, Answer: func(uint32) ([]byte, bool) { return long(100), true }})
		for range 50 { // 5 s; each answer to everybody takes 0.75 s
			if err := a.Request(t.Context(), 65242, Broadcast); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(1500 * time.Millisecond)
		n := len(h.of(65242))
		if n < 3 || n > 8 {
			t.Errorf("%d answers in 5 s", n)
		}
		time.Sleep(10 * time.Second)
		if later := len(h.of(65242)); later != n {
			t.Errorf("%d answers were still waiting", later-n)
		}
	})
}

func TestMessagesOfEveryLength(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		a, _ := w.node(Config{Name: name(t, 1, false), Address: 1, MaxMessage: 1 << 20})
		b, hb := w.node(Config{Name: name(t, 2, false), Address: 2, MaxMessage: 1 << 20})
		_, listening := w.node(Config{Listen: true, MaxMessage: 1 << 20})
		for _, size := range []int{1, 8, 9, 14, 15, 1784, 1785, 1786, 4000, 70000} {
			m := Message{PGN: 0xEF00, Priority: 6, Dst: 2, Data: long(size)}
			if err := a.Send(t.Context(), m); err != nil {
				t.Fatalf("%d bytes: %v", size, err)
			}
			synctest.Wait()
			for who, h := range map[string]*heard{"its receiver": hb, "one who listens": listening} {
				got := h.of(0xEF00)
				if len(got) == 0 || !bytes.Equal(got[len(got)-1].Data, m.Data) || got[len(got)-1].Src != 1 || got[len(got)-1].Dst != 2 {
					t.Fatalf("%d bytes at %s: %d messages", size, who, len(got))
				}
			}
			if size > maxPlain {
				continue
			}
			m = Message{PGN: 0xFECA, Priority: 6, Dst: Broadcast, Data: long(size)}
			from := time.Now()
			if err := b.Send(t.Context(), m); err != nil {
				t.Fatalf("%d bytes to everybody: %v", size, err)
			}
			if size == 1785 && time.Since(from) < 255*broadcastGap {
				t.Error("the packets to everybody came too fast")
			}
			synctest.Wait()
			if got := listening.of(0xFECA); !bytes.Equal(got[len(got)-1].Data, m.Data) {
				t.Fatalf("%d bytes to everybody", size)
			}
		}
		if err := a.Send(t.Context(), Message{PGN: 0xFECA, Dst: Broadcast, Data: long(1786)}); err == nil {
			t.Error("more than fits was sent to everybody")
		}
	})
}

func TestALongMessageThatGoesWrong(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		a, _ := w.node(Config{Name: name(t, 1, false), Address: 1})
		w.node(Config{Name: name(t, 2, false), Address: 2, MaxMessage: 100})
		if err := a.Send(t.Context(), Message{PGN: 0xEF00, Dst: 2, Data: long(101)}); err == nil || !strings.Contains(err.Error(), "no room") {
			t.Errorf("one longer than it takes: %v", err)
		}
		if err := a.Send(t.Context(), Message{PGN: 0xEF00, Dst: 9, Data: long(50)}); err == nil || !strings.Contains(err.Error(), "address 9 did not take") {
			t.Errorf("to nobody: %v", err)
		}
		if err := a.Send(t.Context(), Message{PGN: 0xEF00, Dst: 2, Data: long(100)}); err != nil {
			t.Errorf("after both: %v", err)
		}
	})
}

// raw plays a node by hand.
func raw(t *testing.T, b *canbus.Bus, id uint32, data ...byte) {
	t.Helper()
	f, err := canbus.NewExtended(canbus.ID(id), data)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Send(t.Context(), &f); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
}

func TestALostPacketIsAskedForAgain(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		_, h := w.node(Config{Name: name(t, 2, false), Address: 2})
		b := w.bus()
		sub, err := b.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		next := func() []byte {
			t.Helper()
			f, err := sub.Receive(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return f.Data[:f.Len]
		}
		raw(t, b, 0x1CEC0205, 16, 20, 0, 3, 0xFF, 0, 0xEF, 0)
		if got := next(); !bytes.Equal(got, []byte{17, 3, 1, 0xFF, 0xFF, 0, 0xEF, 0}) {
			t.Fatalf("permission: %v", got)
		}
		raw(t, b, 0x1CEB0205, append([]byte{1}, long(20)[:7]...)...)
		raw(t, b, 0x1CEB0205, append([]byte{3}, append(long(20)[14:], 0xFF)...)...)
		if got := next(); !bytes.Equal(got, []byte{17, 2, 2, 0xFF, 0xFF, 0, 0xEF, 0}) {
			t.Fatalf("again from the second: %v", got)
		}
		raw(t, b, 0x1CEB0205, append([]byte{2}, long(20)[7:14]...)...)
		raw(t, b, 0x1CEB0205, append([]byte{3}, append(long(20)[14:], 0xFF)...)...)
		if got := next(); !bytes.Equal(got, []byte{19, 20, 0, 3, 0xFF, 0, 0xEF, 0}) {
			t.Fatalf("done: %v", got)
		}
		if got := h.of(0xEF00); len(got) != 1 || !bytes.Equal(got[0].Data, long(20)) {
			t.Errorf("the message: %v", got)
		}
		// One that stops halfway is ended by its time, with the reason.
		raw(t, b, 0x1CEC0205, 16, 20, 0, 3, 0xFF, 0, 0xEF, 0)
		next()
		if got := next(); !bytes.Equal(got, []byte{255, 3, 0xFF, 0xFF, 0xFF, 0, 0xEF, 0}) {
			t.Fatalf("given up: %v", got)
		}
	})
}

func TestAskingForAGroup(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		a, h := w.node(Config{Name: name(t, 1, false), Address: 1})
		w.node(Config{Name: name(t, 2, false), Address: 2, Answer: func(pgn uint32) ([]byte, bool) {
			return map[uint32][]byte{65253: long(8), 65242: long(30)}[pgn], pgn == 65253 || pgn == 65242
		}})
		ask := func(pgn uint32, dst uint8) {
			t.Helper()
			if err := a.Request(t.Context(), pgn, dst); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
		ask(65253, 2)
		if got := h.of(65253); len(got) != 1 || !bytes.Equal(got[0].Data, long(8)) {
			t.Errorf("a short one: %v", got)
		}
		ask(65242, 2)
		if got := h.of(65242); len(got) != 1 || got[0].Dst != 1 || !bytes.Equal(got[0].Data, long(30)) {
			t.Errorf("a long one: %v", got)
		}
		ask(65000, 2)
		got := h.of(PGNAck)
		if len(got) != 1 {
			t.Fatalf("one it does not have: %v", got)
		}
		if pgn, err := Refusal(got[0]); pgn != 65000 || err == nil || !strings.Contains(err.Error(), "address 2 does not have") {
			t.Errorf("one it does not have: %d, %v", pgn, err)
		}
		ask(65000, Broadcast)
		if len(h.of(PGNAck)) != 1 {
			t.Error("a question to everybody was refused")
		}
	})
}

func TestACommandedAddressIsTaken(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		a, _ := w.node(Config{Name: name(t, 1, false), Address: 1})
		b, _ := w.node(Config{Name: name(t, 2, true), Address: 2})
		if err := a.Send(t.Context(), Message{PGN: PGNCommanded, Priority: 6, Dst: Broadcast, Data: append(name(t, 2, true).bytes(), 77)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		at(t, b, 77)
		at(t, a, 1)
		// One whose address is fixed keeps it.
		if err := b.Send(t.Context(), Message{PGN: PGNCommanded, Priority: 6, Dst: Broadcast, Data: append(name(t, 1, false).bytes(), 78)}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		at(t, a, 1)
	})
}

func TestStartEndsWithItsContext(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := Start(ctx, w.bus(), Config{Name: 1, Address: 1}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v", err)
		}
	})
}

// A node that lost its address gets it back when who took it is gone, and not while it is there, however quiet.
func TestALostAddressIsTakenAgain(t *testing.T) {
	inTime(t, func(t *testing.T, w *network) {
		n, _ := w.node(Config{Name: name(t, 20, false), Address: 40})
		other, _ := w.node(Config{Name: name(t, 10, false), Address: 40})
		time.Sleep(time.Minute)
		if a, err := n.Address(); err == nil {
			t.Fatalf("it has %d while the other is there", a)
		}
		at(t, other, 40)
		other.Close()
		time.Sleep(15 * time.Second)
		at(t, n, 40)
		if err := n.Send(t.Context(), Message{PGN: 61444, Priority: 3, Dst: Broadcast, Data: long(8)}); err != nil {
			t.Error(err)
		}
	})
}
