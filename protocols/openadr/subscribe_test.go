// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	oadr "github.com/otfabric/go-openadr"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A subscription reports an event's start and end as they come, and a change the VTN notifies as it is fetched, with
// no refresh between (an hour).
func TestASubscriptionReportsIntervalsAsTheyStartAndEnd(t *testing.T) {
	srv, bl := vtn(t)
	ctx := context.Background()
	prog, err := bl.CreateProgram(ctx, oadr.Program{Name: "tariff"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(4 * time.Second).UTC().Truncate(time.Second).Add(time.Second)
	event := func(v float64) oadr.Event {
		return oadr.Event{ProgramID: prog.ID, Name: "peak", IntervalPeriod: &oadr.IntervalPeriod{Start: &start, Duration: dur("PT2S")},
			Intervals: []oadr.Interval{{ID: 0, Payloads: []oadr.ValuesMap{{Type: "PRICE", Values: []oadr.Value{oadr.Number(v)}}}}}}
	}
	ev, err := bl.CreateEvent(ctx, event(0.4))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig(fmt.Sprintf(`{"url":%q,"clientId":"ven","clientSecret":"ven-secret","tokenUrl":%q,"venName":"gw","refreshSeconds":3600,"notifications":"websocket"}`,
		srv.URL, srv.URL+"/auth/token"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := dial(ctx, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	type seen struct {
		at time.Time
		v  *pb.Value
	}
	var mu sync.Mutex
	var got []seen
	active, next := item(1, "program/tariff/active", pb.WireType_BOOL), item(2, "event/tariff/PRICE/next", pb.WireType_FLOAT64)
	stop, err := c.Subscribe(ctx, []*pb.Item{active, next}, 1000, func(vs []*pb.Value) {
		mu.Lock()
		for _, v := range vs {
			got = append(got, seen{time.Now(), v})
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	// wait waits for the point reported as want after `after`, until by.
	wait := func(what string, id uint32, want any, after, by time.Time) {
		t.Helper()
		for {
			mu.Lock()
			for _, s := range got {
				if x, _ := drv.FromValue(s.v); s.v.GetItemId() == id && s.v.GetQuality() == drv.QualityGood && x == want && !s.at.Before(after) {
					t.Logf("%s: reported %v after", what, s.at.Sub(after).Round(time.Millisecond))
					mu.Unlock()
					return
				}
			}
			mu.Unlock()
			if time.Now().After(by) {
				t.Fatalf("%s: not reported by %v", what, by)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("the next price", 2, 0.4, time.Now().Add(-time.Minute), time.Now().Add(3*time.Second))
	// A change notified over the WebSocket, reported as fetched.
	e2 := event(0.7)
	e2.ID = ev.ID
	updated := time.Now() // before it is asked for: the report may be there before the answer
	if _, err := bl.UpdateEvent(ctx, e2); err != nil {
		t.Fatal(err)
	}
	wait("the changed next price", 2, 0.7, updated, updated.Add(3*time.Second))
	if time.Now().After(start) {
		t.Fatal("the event started before its start was waited for")
	}
	wait("the event's start", 1, true, start, start.Add(500*time.Millisecond))
	end := start.Add(2 * time.Second)
	wait("the event's end", 1, false, end, end.Add(500*time.Millisecond))
}
