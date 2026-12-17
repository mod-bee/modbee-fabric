// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// clock is a Stats whose time the test moves.
func clock(t0 time.Time) (*Stats, func(time.Duration)) {
	s := NewStats()
	now := t0
	s.now = func() time.Time { return now }
	return s, func(d time.Duration) { now = now.Add(d) }
}

func TestStatsCountsClientsAndRequests(t *testing.T) {
	s, tick := clock(time.Unix(1_800_000_000, 0))
	s.Join("10.0.0.5:4001", "10.0.0.5")
	tick(time.Second)
	s.Join("10.0.0.5:4002", "10.0.0.5")
	s.Request("10.0.0.5:4001")
	s.Request("10.0.0.5:4001")
	s.Request("10.0.0.5:4002")
	s.Request("10.0.0.9:5000") // not joined: the totals only
	s.Exception()
	s.Refuse()

	v := s.View()
	if len(v.Clients) != 2 || v.Clients[0].Requests != 2 || v.Clients[1].Requests != 1 || v.Clients[0].Address != "10.0.0.5" {
		t.Fatalf("clients %+v", v.Clients)
	}
	if v.Requests != 4 || v.RequestsPerMinute != 4 || v.Exceptions != 1 || v.Refused != 1 || v.LastError != nil {
		t.Fatalf("status %+v", v)
	}

	s.Leave("10.0.0.5:4001")
	if v := s.View(); len(v.Clients) != 1 || v.Clients[0].Requests != 1 {
		t.Fatalf("after a client left: %+v", v.Clients)
	}
}

func TestStatsRequestsPerMinuteIsTheLastMinute(t *testing.T) {
	s, tick := clock(time.Unix(1_800_000_000, 0))
	s.Request("a")
	tick(30 * time.Second)
	s.Request("a")
	s.Request("a")
	if v := s.View(); v.RequestsPerMinute != 3 {
		t.Fatalf("within a minute: %d, want 3", v.RequestsPerMinute)
	}
	tick(31 * time.Second) // the first request is older than a minute
	if v := s.View(); v.RequestsPerMinute != 2 || v.Requests != 3 {
		t.Fatalf("61 s on: %d per minute, %d in all; want 2, 3", v.RequestsPerMinute, v.Requests)
	}
	tick(10 * time.Minute)
	if v := s.View(); v.RequestsPerMinute != 0 || v.Requests != 3 {
		t.Fatalf("idle: %d per minute, %d in all; want 0, 3", v.RequestsPerMinute, v.Requests)
	}
}

func TestStatsFailKeepsTheLastErrorAndSaysWhenItIsNew(t *testing.T) {
	s, tick := clock(time.Unix(1_800_000_000, 0))
	if !s.Fail("core: connection refused") {
		t.Fatal("a first error is new")
	}
	tick(time.Second)
	if s.Fail("core: connection refused") {
		t.Fatal("the same error again is not new")
	}
	if v := s.View(); v.LastError == nil || v.LastError.Message != "core: connection refused" || !v.LastError.At.Equal(time.Unix(1_800_000_001, 0)) {
		t.Fatalf("last error %+v", v.LastError)
	}
	if !s.Fail("refused a client") {
		t.Fatal("another error is new")
	}
}

func TestStatsJSONIsWhatCoreReads(t *testing.T) {
	b, err := json.Marshal(NewStats().View())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != `{"clients":[],"requestsPerMinute":0,"requests":0,"exceptions":0,"refused":0,"lastError":null}` {
		t.Fatalf("json %s", got)
	}
}

func TestStatsIsSafeForConcurrentUse(t *testing.T) {
	s := NewStats()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn := string(rune('a' + i))
			s.Join(conn, conn)
			for range 100 {
				s.Request(conn)
				s.Exception()
				_ = s.View()
			}
			s.Leave(conn)
		}()
	}
	wg.Wait()
	if v := s.View(); v.Requests != 800 || v.Exceptions != 800 || len(v.Clients) != 0 {
		t.Fatalf("status %+v", v)
	}
}
