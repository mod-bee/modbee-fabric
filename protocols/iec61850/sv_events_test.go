package iec61850

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec61850/sv"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// svStreamOn starts the demo merging unit (DemoMU01, 4000 samples/s) on a hub and dials a subscriber to it; the
// returned func stops the publisher.
func svStreamOn(t *testing.T, timeoutMs int) (drv.Conn, func()) {
	t.Helper()
	hub := sv.NewHub()
	cb, err := sv.ControlBlockFromSCL(demoDoc(t), "DemoIED", "LD1", "MSVCB01")
	if err != nil {
		t.Fatal(err)
	}
	pcfg, err := cb.PublisherConfig()
	if err != nil {
		t.Fatal(err)
	}
	port := hub.NewPort(sv.MAC{0x02, 0, 0, 0, 0, 1})
	pcfg.Src = port.HardwareAddr()
	pcfg.Source = func(info sv.SampleInfo, dst []byte) []byte {
		var s sv.LESample
		s.Current[0].Value = sv.AmpsCount(100 * math.Sqrt2 * math.Sin(2*math.Pi*50*float64(info.Index)/4000))
		return s.Append(dst)
	}
	pub, err := sv.NewPublisher(port, pcfg)
	if err != nil {
		t.Fatal(err)
	}
	pctx, stopPub := context.WithCancel(context.Background())
	t.Cleanup(stopPub)
	go func() { _ = pub.Run(pctx) }()
	cfg, _ := json.Marshal(map[string]any{"interface": "eth0", "streamTimeoutMs": timeoutMs})
	c, err := (&SV{open: onHub(hub)}).Dial(context.Background(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, stopPub
}

type svReports struct {
	mu  sync.Mutex
	got []*pb.Value
	at  []time.Time
}

func (r *svReports) add(v []*pb.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range v {
		r.got, r.at = append(r.got, x), append(r.at, time.Now())
	}
}

// count is the reports of an item, and when the first with this quality came after a time.
func (r *svReports) count(id uint32, q uint32, after time.Time) (int, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, first := 0, time.Time{}
	for i, v := range r.got {
		if v.GetItemId() == id {
			n++
			if first.IsZero() && v.GetQuality() == q && r.at[i].After(after) {
				first = r.at[i]
			}
		}
	}
	return n, first
}

// A stream that is never heard does not slow the reports of the class's other stream.
func TestASilentStreamDoesNotSlowItsClass(t *testing.T) {
	c, _ := svStreamOn(t, 500)
	var r svReports
	items := []*pb.Item{item(1, "DemoMU01#IA", pb.WireType_FLOAT64, ""), item(2, "NeverHeard#IA", pb.WireType_FLOAT64, "")}
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), items, 100, r.add)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	time.Sleep(time.Second)
	if n, _ := r.count(1, drv.QualityGood, time.Time{}); n < 7 {
		t.Errorf("%d reports of DemoMU01#IA in 1 s at a period of 100 ms, want about 10", n)
	}
	if _, at := r.count(2, drv.QualityNotConnected, time.Time{}); at.IsZero() {
		t.Error("the stream never heard was not reported not connected")
	}
}

// A stream that stops is reported not connected at its timeout, not at the next period.
func TestAStoppedStreamIsReportedAtItsTimeout(t *testing.T) {
	c, stopPub := svStreamOn(t, 200)
	var r svReports
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "DemoMU01#IA", pb.WireType_FLOAT64, "")}, 10000, r.add)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	time.Sleep(300 * time.Millisecond)
	stopped := time.Now()
	stopPub()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, at := r.count(1, drv.QualityNotConnected, stopped); !at.IsZero() {
			if d := at.Sub(stopped); d > time.Second {
				t.Fatalf("reported not connected %v after the stream stopped, want about its 200 ms timeout", d)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the stopped stream was not reported within 3 s (period 10 s)")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
