// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// reports collects what a subscription reports, in order.
type reports struct {
	mu   sync.Mutex
	vals []*pb.Value
}

func (r *reports) add(v []*pb.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vals = append(r.vals, v...)
}

// of is what was reported for one item, in order.
func (r *reports) of(id uint32) []*pb.Value {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*pb.Value
	for _, v := range r.vals {
		if v.GetItemId() == id {
			out = append(out, v)
		}
	}
	return out
}

// records is the scan records reported for one item (its "no value yet" left out).
func (r *reports) records(t *testing.T, id uint32) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, v := range r.of(id) {
		if v.GetQuality() != drv.QualityGood {
			continue
		}
		x, err := drv.FromValue(v)
		rec, ok := x.(map[string]any)
		if err != nil || !ok {
			t.Fatalf("a scan is a record, not %v (%v)", x, err)
		}
		out = append(out, rec)
	}
	return out
}

func goodOf(vals []*pb.Value) []*pb.Value {
	var out []*pb.Value
	for _, v := range vals {
		if v.GetQuality() == drv.QualityGood {
			out = append(out, v)
		}
	}
	return out
}

func subscribe(t *testing.T, c *conn, periodMs uint32, items ...*pb.Item) *reports {
	t.Helper()
	r := &reports{}
	stop, err := c.Subscribe(context.Background(), items, periodMs, r.add)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return r
}

func TestScanAddressIsReadAsJSONOnly(t *testing.T) {
	if _, err := New().Validate(&pb.Item{Address: "scan", WireType: pb.WireType_JSON}); err != nil {
		t.Error(err)
	}
	if _, err := New().Validate(&pb.Item{Address: "when:^]C1|scan", WireType: pb.WireType_STRING}); err == nil {
		t.Error("a scan read as text would make the same code twice one value")
	}
	if _, err := New().Validate(&pb.Item{Address: "line", WireType: pb.WireType_JSON}); err == nil {
		t.Error("only a scan point is read as json")
	}
}

func TestScanTheSameCodeTwiceIsTwoRecords(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x"})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	start := time.Now()
	go func() { _, _ = io.WriteString(dev, "4006381333931\r\n4006381333931\r\n") }()
	eventually(t, "two scans", func() bool { return len(r.records(t, 1)) == 2 })
	recs := r.records(t, 1)
	for i, rec := range recs {
		if rec["text"] != "4006381333931" || rec["count"] != float64(i+1) {
			t.Errorf("scan %d: %v", i+1, rec)
		}
		at, err := time.Parse(time.RFC3339Nano, rec["at"].(string))
		if err != nil || at.Before(start.Add(-time.Millisecond)) || at.After(time.Now()) || !strings.HasSuffix(rec["at"].(string), "Z") {
			t.Errorf("scan %d arrived at %v (%v)", i+1, rec["at"], err)
		}
	}
	if good := goodOf(r.of(1)); len(good) == 2 && drv.SameValue(good[0], good[1]) {
		t.Error("two scans of one code must be two changes: the host reports only a change")
	}
	if good := goodOf(r.of(1)); len(good) == 2 && good[0].GetSourceTsMs() >= good[1].GetSourceTsMs() {
		t.Errorf("two scans read in one chunk share a millisecond (%d, %d): history would keep one", good[0].GetSourceTsMs(), good[1].GetSourceTsMs())
	}
}

func TestScansBetweenReadsAreAllReported(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x"})
	// A scan class read once a minute: every code still arrives, as it is read.
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	go func() { _, _ = io.WriteString(dev, "A1\r\nB2\r\nC3\r\n") }()
	eventually(t, "three scans", func() bool { return len(r.records(t, 1)) == 3 })
	for i, want := range []string{"A1", "B2", "C3"} {
		if got := r.records(t, 1)[i]["text"]; got != want {
			t.Errorf("scan %d: %v, want %s (in the order read)", i+1, got, want)
		}
	}
}

func TestScanBeforeTheFirstCodeHasNoValueYet(t *testing.T) {
	c, _ := rig(t, Config{SerialPort: "x"})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	first := r.of(1)
	if len(first) != 1 || first[0].GetQuality() != drv.QualityBad || first[0].GetV() != nil {
		t.Errorf("before any code: %v (a listening point with no message reads bad, with no value)", first)
	}
	if v := read(t, c, item(1, "scan", pb.WireType_JSON)); v[0].GetQuality() != drv.QualityBad || v[0].GetV() != nil {
		t.Errorf("read before any code: %v", v[0])
	}
}

func TestIdleReaderIsNotStaleAndDoesNotFailTheLine(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", StaleMs: 100, TimeoutMs: 100})
	scan := item(1, "scan", pb.WireType_JSON)
	r := subscribe(t, c, 20, scan)
	time.Sleep(300 * time.Millisecond) // silent past the stale time and the timeout: a reader waiting for a carton
	if _, err := c.Read(context.Background(), []*pb.Item{scan}); err != nil {
		t.Errorf("a silent reader failed the line: %v", err)
	}
	select {
	case err := <-c.Failed():
		t.Errorf("a silent reader failed the line: %v", err)
	default:
	}
	go func() { _, _ = io.WriteString(dev, "X9\r\n") }()
	eventually(t, "a scan", func() bool { return len(r.records(t, 1)) == 1 })
	time.Sleep(300 * time.Millisecond)
	if v := read(t, c, scan)[0]; v.GetQuality() != drv.QualityGood {
		t.Errorf("an old scan reads %d, not good: a scan never goes stale", v.GetQuality())
	}
	for _, v := range r.of(1) {
		if v.GetQuality() == drv.QualityStale {
			t.Error("a scan was reported stale")
		}
	}
}

func TestScanWhenFiltersTheMessages(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x"})
	r := subscribe(t, c, 60_000, item(1, "when:^]C1|scan", pb.WireType_JSON), item(2, "scan", pb.WireType_JSON))
	go func() { _, _ = io.WriteString(dev, "]C1010400638133393110ABC\r\n]E04006381333931\r\n") }()
	eventually(t, "both scans on the open point", func() bool { return len(r.records(t, 2)) == 2 })
	gs1 := r.records(t, 1)
	if len(gs1) != 1 || gs1[0]["text"] != "]C1010400638133393110ABC" || gs1[0]["count"] != float64(1) {
		t.Errorf("the GS1-128 point: %v", gs1)
	}
	if all := r.records(t, 2); all[1]["text"] != "]E04006381333931" || all[1]["count"] != float64(2) {
		t.Errorf("the open point: %v", all)
	}
}

func TestScanSubscriptionKeepsTheOtherPointsReadAtThePeriod(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", StaleMs: 60_000})
	r := subscribe(t, c, 20, item(1, "scan", pb.WireType_JSON), item(2, "when:^ST,|field:3", pb.WireType_FLOAT64))
	go func() { _, _ = io.WriteString(dev, "ST,GS,+0001.500,kg\r\n") }()
	eventually(t, "the weight", func() bool {
		v := r.of(2)
		if len(v) == 0 {
			return false
		}
		f, _ := drv.FromValue(v[len(v)-1])
		return f == 1.5
	})
	if n := len(r.records(t, 1)); n != 1 {
		t.Errorf("the scan point holds every message: %d", n)
	}
}

func TestSilentLineWithOtherPointsStillFailsThroughTheWatcher(t *testing.T) {
	c, _ := rig(t, Config{SerialPort: "x", StaleMs: 100, TimeoutMs: 100})
	subscribe(t, c, 20, item(1, "scan", pb.WireType_JSON), item(2, "line", pb.WireType_STRING))
	select {
	case err := <-c.Failed():
		if !strings.Contains(err.Error(), "sent nothing") {
			t.Errorf("reason: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a line whose value points hear nothing must still fail, as without a scan point")
	}
}

func TestScanOnAPollingLineReadsBad(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 200})
	go echoDevice(dev, func(string) []string { return []string{"OK"} }, nil)
	r := subscribe(t, c, 20, item(1, "scan", pb.WireType_JSON))
	eventually(t, "a reading", func() bool { return len(r.of(1)) > 0 })
	if v := r.of(1)[0]; v.GetQuality() != drv.QualityBad {
		t.Errorf("a scan on a polling line: %v", v)
	}
}
