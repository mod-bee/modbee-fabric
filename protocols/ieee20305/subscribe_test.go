// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	sep "github.com/otfabric/go-ieee20305"
)

// A control's start and end are reported as they happen, not at the subscription's next period: a control shorter
// than the period is seen too.
func TestAControlsStartAndEndAreReportedAtOnce(t *testing.T) {
	var start time.Time
	r := startServer(t, func(c *sep.DERControl) {
		start = time.Unix(int64(c.Interval.Start), 0).Add(3 * time.Second)
		c.Interval = sep.DateTimeInterval{Start: sep.TimeType(start.Unix()), Duration: 2}
	})
	c, err := dial(context.Background(), Config{URL: r.url, CertPem: r.certPem, KeyPem: r.keyPem, CaPem: r.caPem, PIN: 111115, TimeoutMs: 5000}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	type seen struct {
		at     time.Time
		active any
	}
	var mu sync.Mutex
	var reports []seen
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "der/active", pb.WireType_BOOL)}, 60000, func(vs []*pb.Value) {
		v, _ := drv.FromValue(vs[0])
		mu.Lock()
		reports = append(reports, seen{time.Now(), v})
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	first := func(active bool, after time.Time) (time.Time, bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range reports {
			if s.active == active && !s.at.Before(after) {
				return s.at, true
			}
		}
		return time.Time{}, false
	}
	end := start.Add(2 * time.Second)
	for _, want := range []struct {
		active bool
		at     time.Time
	}{{true, start}, {false, end}} {
		deadline := want.at.Add(time.Second)
		for {
			if at, ok := first(want.active, want.at.Add(-100*time.Millisecond)); ok {
				t.Logf("active %v reported %v after its time", want.active, at.Sub(want.at).Round(time.Millisecond))
				break
			}
			if time.Now().After(deadline) {
				mu.Lock()
				t.Fatalf("active %v was not reported within a second of %v: %v", want.active, want.at, reports)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
