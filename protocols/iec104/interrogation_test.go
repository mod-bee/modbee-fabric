// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

import (
	"context"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func interrogated(t *testing.T, c drv.Conn) {
	t.Helper()
	eventually(t, "the interrogation on connecting", func() bool {
		return readOne(t, c, item(100, "47/interrogation", pb.WireType_INT64)).GetQuality() == drv.QualityGood
	})
}

// A subscription has its points from what the connection's interrogation and the station's reports since keep: it does
// not interrogate the station again (one scan class after another would each have asked for every point).
func TestASubscriptionDoesNotInterrogateAgain(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), nil)
	interrogated(t, c)
	for i := range 2 {
		got := make(chan []*pb.Value, 4)
		stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(uint32(i+1), "47/12", pb.WireType_BOOL)}, 0,
			func(vs []*pb.Value) { got <- vs })
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		select {
		case vs := <-got:
			if !vs[0].GetB() || vs[0].GetQuality() != drv.QualityGood {
				t.Fatalf("subscription %d: %v", i, vs[0])
			}
		case <-time.After(time.Second):
			t.Fatalf("subscription %d had no value", i)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := st.interrogations(); n != 1 {
		t.Fatalf("%d interrogations, want the one on connecting", n)
	}
}

// A command to a point the station has reported goes at once, though an interrogation is under way: its type is
// known.
func TestACommandDoesNotWaitForAnInterrogation(t *testing.T) {
	st := startStation(t)
	c := dialStation(t, st.port(), map[string]any{"interrogateS": 1})
	interrogated(t, c)
	st.mu.Lock()
	st.slowGI = 3 * time.Second
	st.mu.Unlock()
	eventually(t, "the periodic interrogation", func() bool { return st.interrogations() >= 2 })
	began := time.Now()
	if s := writeOne(c, item(1, "47/12", pb.WireType_BOOL), &pb.Value{V: &pb.Value_B{B: false}}); !s.GetOk() {
		t.Fatal(s.GetError())
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Fatalf("the command took %v", took)
	}
}
