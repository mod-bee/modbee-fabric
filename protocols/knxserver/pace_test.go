// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/cemi"
	"github.com/otfabric/go-knx/server"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type sentLog struct {
	mu  sync.Mutex
	at  []time.Time
	ga  []knx.GroupAddress
	val []byte
}

func (l *sentLog) send(f *cemi.LData) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at = append(l.at, time.Now())
	l.ga = append(l.ga, knx.GroupAddress(f.Destination))
	l.val = append(l.val, f.TPDU[len(f.TPDU)-1])
}

func (l *sentLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.at)
}

func frame(g knx.GroupAddress, v byte) *cemi.LData {
	return cemi.NewGroupFrame(cemi.LDataInd, 0x11fa, g, knx.PriorityLow, []byte{0x00, 0x80, v})
}

// A burst goes out at most rate a second, each group address once with its newest value, in the order they first waited.
func TestPacer_RateAndNewestValue(t *testing.T) {
	var l sentLog
	p := newPacer(50, l.send)
	for round := range 10 {
		for g := range 5 {
			p.put(knx.GroupAddress(0x0a00+g), frame(knx.GroupAddress(0x0a00+g), byte(round)))
		}
	}
	if p.waiting() != 5 {
		t.Fatalf("%d waiting, want 5 (one per group address)", p.waiting())
	}
	go p.run(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for l.count() < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond) // nothing more comes
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.at) != 5 {
		t.Fatalf("sent %d telegrams, want 5", len(l.at))
	}
	for i := range 5 {
		if l.ga[i] != knx.GroupAddress(0x0a00+i) || l.val[i] != 9 {
			t.Fatalf("telegram %d: %s = %d, want %s = 9", i, l.ga[i], l.val[i], knx.GroupAddress(0x0a00+i))
		}
		if i > 0 {
			if gap := l.at[i].Sub(l.at[i-1]); gap < 19*time.Millisecond {
				t.Fatalf("telegrams %d and %d %v apart, want at least 20 ms (50 a second)", i-1, i, gap)
			}
		}
	}
}

// A group address that changes while it waits keeps its turn; one that changes after it was sent waits again, last.
func TestPacer_KeepsTurn(t *testing.T) {
	var l sentLog
	p := newPacer(0, l.send)
	a, b := knx.GroupAddress(1), knx.GroupAddress(2)
	p.put(a, frame(a, 1))
	p.put(b, frame(b, 1))
	p.put(a, frame(a, 2))
	if f := p.next(); knx.GroupAddress(f.Destination) != a || f.TPDU[2] != 2 {
		t.Fatalf("first %v", f)
	}
	p.put(a, frame(a, 3))
	if f := p.next(); knx.GroupAddress(f.Destination) != b {
		t.Fatalf("second %v", f)
	}
	if f := p.next(); knx.GroupAddress(f.Destination) != a || f.TPDU[2] != 3 {
		t.Fatalf("third %v", f)
	}
	if p.next() != nil {
		t.Fatal("nothing waits")
	}
}

// Many transmitting rows changing at once all reach a tunnelling client with their newest values, none dropped by the
// library's queue (128).
func TestServer_TransmitBurstIsPaced(t *testing.T) {
	const n = 160
	cfg := baseConfig()
	var vals []northbound.Value
	for i := range n {
		cfg.Points = append(cfg.Points, Point{TagID: fmt.Sprintf("b%d", i), Path: fmt.Sprintf("Burst/%d", i), DataType: "int",
			Address: fmt.Sprintf("5/1/%d:DPT_Value_1_Ucount", i), Transmit: true})
		vals = append(vals, northbound.Value{ID: fmt.Sprintf("b%d", i), V: 1.0, Q: 192})
	}
	s, _, addr := start(t, cfg)
	s.SetValues(vals)
	settle(t, s)
	c := dial(t, addr)
	var gas []knx.GroupAddress
	for i := range n {
		gas = append(gas, knx.MustParseGroupAddress(fmt.Sprintf("5/1/%d", i)))
	}
	sub := c.Subscribe(n+8, gas...)
	// The burst: every row changes twice; the pacer sends the first one or two before the second change, the others
	// wait and go out once, with 3.
	start := time.Now()
	for _, v := range []float64{2, 3} {
		next := make([]northbound.Value, n)
		for i := range n {
			next[i] = northbound.Value{ID: fmt.Sprintf("b%d", i), V: v, Q: 192}
		}
		s.SetValues(next)
	}
	got := map[knx.GroupAddress]string{}
	threes, telegrams := 0, 0
	timeout := time.After(time.Duration(n)*time.Second/server.DefaultRoutingRate + 3*time.Second)
	for threes < n {
		select {
		case tg := <-sub.C():
			v, err := tg.Decode("5.010")
			if err != nil {
				t.Fatal(err)
			}
			telegrams++
			if got[tg.Group] == "3" {
				t.Fatalf("%s sent again after its newest value", tg.Group)
			}
			if got[tg.Group] = fmt.Sprint(v); got[tg.Group] == "3" {
				threes++
			}
		case <-timeout:
			t.Fatalf("%d of %d newest values came", threes, n)
		}
	}
	if telegrams > n+10 {
		t.Fatalf("%d telegrams for %d group addresses: the changes that waited were not sent once", telegrams, n)
	}
	if took, least := time.Since(start), time.Duration(telegrams-1)*time.Second/server.DefaultRoutingRate; took < least*9/10 {
		t.Fatalf("%d telegrams in %v, faster than %d a second", telegrams, took, server.DefaultRoutingRate)
	}
	if st := s.Status(); st.LastError != nil && strings.Contains(st.LastError.Message, "dropped") {
		t.Fatalf("drops: %s", st.LastError.Message)
	}
}
