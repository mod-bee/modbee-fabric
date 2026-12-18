// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/knxnetip"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// fakeBus stands in for the tunnel: devices answer reads of the group addresses in `answers` (the others never do),
// and telegrams come from `telegram`. Like the tunnel, it does not hand the connection's own writes back.
type fakeBus struct {
	mu      sync.Mutex
	answers map[knx.GroupAddress][]byte
	reads   []time.Time
	readOf  map[knx.GroupAddress]int
	fn      func(knx.GroupAddress, []byte, time.Time)
	done    chan struct{}
}

func ga(t testing.TB, s string) knx.GroupAddress {
	t.Helper()
	g, err := knx.ParseGroupAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// bytesOf is a value as a datapoint type's group bytes.
func bytesOf(t testing.TB, name string, v any) []byte {
	t.Helper()
	b, err := byName[name].Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newFakeBus(t testing.TB, answers map[string][]byte) *fakeBus {
	b := &fakeBus{answers: map[knx.GroupAddress][]byte{}, readOf: map[knx.GroupAddress]int{}, done: make(chan struct{})}
	for a, v := range answers {
		b.answers[ga(t, a)] = v
	}
	return b
}

func (b *fakeBus) Read(_ context.Context, g knx.GroupAddress) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads = append(b.reads, time.Now())
	b.readOf[g]++
	if v, ok := b.answers[g]; ok {
		return v, nil
	}
	return nil, knx.ErrTimeout
}

func (b *fakeBus) Write(context.Context, knx.GroupAddress, apdu.GroupValue) error { return nil }

func (b *fakeBus) OnTelegram(fn func(knx.GroupAddress, []byte, time.Time)) { b.fn = fn }

// telegram is a device's write on the bus.
func (b *fakeBus) telegram(t testing.TB, a string, data []byte) { b.fn(ga(t, a), data, time.Now()) }

func (b *fakeBus) count(t testing.TB, a string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readOf[ga(t, a)]
}

func (b *fakeBus) Done() <-chan struct{}                    { return b.done }
func (b *fakeBus) Err() error                               { return nil }
func (b *fakeBus) Close() error                             { return nil }
func (b *fakeBus) Describe(context.Context) (string, error) { return "", errors.New("no description") }

// The fake bus manages no device: management points are proven against go-knx's own server (manage_test.go).
var errUnmanaged = errors.New("not managed")

func (b *fakeBus) Descriptor(context.Context, knx.IndividualAddress) (uint16, error) {
	return 0, errUnmanaged
}
func (b *fakeBus) PropertyRead(context.Context, knx.IndividualAddress, uint8, uint8, uint16, uint8) ([]byte, error) {
	return nil, errUnmanaged
}
func (b *fakeBus) PropertyWrite(context.Context, knx.IndividualAddress, uint8, uint8, uint16, uint8, []byte) error {
	return errUnmanaged
}
func (b *fakeBus) FeatureGet(context.Context, knxnetip.FeatureID) ([]byte, error) {
	return nil, errUnmanaged
}
func (b *fakeBus) FeatureSet(context.Context, knxnetip.FeatureID, []byte) error { return errUnmanaged }
func (b *fakeBus) InterfaceRead(context.Context, uint16, uint8, uint8, uint16, uint8) ([]byte, error) {
	return nil, errUnmanaged
}
func (b *fakeBus) InterfaceWrite(context.Context, uint16, uint8, uint8, uint16, uint8, []byte) error {
	return errUnmanaged
}

func testConn(t *testing.T, b *fakeBus, cfg Config) *conn {
	t.Helper()
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	c := newConn(b, cfg)
	go c.reader()
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type collected struct {
	mu   sync.Mutex
	last map[uint32]*pb.Value
}

func (s *collected) send(vs []*pb.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vs {
		s.last[v.GetItemId()] = v
	}
}

func (s *collected) get(id uint32) *pb.Value {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last[id]
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func TestSubscribeReadsAtStartWithinTheRateAndFollowsTelegrams(t *testing.T) {
	answers := map[string][]byte{}
	var items []*pb.Item
	for i := range 10 {
		g := "1/1/" + string(rune('0'+i))
		answers[g] = bytesOf(t, "DPT_Value_2_Count", i)
		items = append(items, &pb.Item{ItemId: uint32(i + 1), Address: g + ":DPT_Value_2_Count", WireType: pb.WireType_INT16, BitIndex: -1})
	}
	b := newFakeBus(t, answers)
	c := testConn(t, b, Config{Host: "h", ReadsPerSecond: 50})
	got := &collected{last: map[uint32]*pb.Value{}}
	stop, err := c.Subscribe(context.Background(), items, 1000, got.send)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if q := got.get(1).GetQuality(); q != drv.QualityBad {
		t.Fatalf("before any telegram the point read %d, not bad", q)
	}
	waitFor(t, "every point read at start", func() bool {
		for i := range 10 {
			if got.get(uint32(i+1)).GetQuality() != drv.QualityGood {
				return false
			}
		}
		return true
	})
	b.mu.Lock()
	reads := append([]time.Time(nil), b.reads...)
	b.mu.Unlock()
	if len(reads) != 10 {
		t.Fatalf("%d reads at start, not one each", len(reads))
	}
	if spread := reads[9].Sub(reads[0]); spread < 150*time.Millisecond {
		t.Fatalf("10 reads at 50 a second went out in %s", spread)
	}
	b.telegram(t, "1/1/3", bytesOf(t, "DPT_Value_2_Count", -7))
	if v, _ := drv.FromValue(got.get(4)); v != int64(-7) {
		t.Fatalf("a telegram reported %v", v)
	}
	// The value now is the telegram's: a read answers it without asking the bus.
	vals, err := c.Read(context.Background(), items[3:4])
	if v, _ := drv.FromValue(vals[0]); err != nil || v != int64(-7) || b.count(t, "1/1/3") != 1 {
		t.Fatalf("read %v (%v), bus reads %d", v, err, b.count(t, "1/1/3"))
	}
}

func TestAPointReadAtStartOffWaitsForATelegram(t *testing.T) {
	b := newFakeBus(t, map[string][]byte{"1/1/1": bytesOf(t, "DPT_Value_2_Count", 5)})
	c := testConn(t, b, Config{Host: "h"})
	it := &pb.Item{ItemId: 1, Address: "1/1/1:DPT_Value_2_Count", WireType: pb.WireType_INT16, BitIndex: -1, OptionsJson: `{"readAtStart":"no"}`}
	got := &collected{last: map[uint32]*pb.Value{}}
	stop, err := c.Subscribe(context.Background(), []*pb.Item{it}, 1000, got.send)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	time.Sleep(300 * time.Millisecond)
	if b.count(t, "1/1/1") != 0 || got.get(1).GetQuality() != drv.QualityBad {
		t.Fatalf("read at start off: %d reads, quality %d", b.count(t, "1/1/1"), got.get(1).GetQuality())
	}
	b.telegram(t, "1/1/1", bytesOf(t, "DPT_Value_2_Count", 9))
	if v, _ := drv.FromValue(got.get(1)); v != int64(9) {
		t.Fatalf("the telegram reported %v", v)
	}
}

func TestADeviceThatNeverAnswersKeepsItsLastTelegram(t *testing.T) {
	b := newFakeBus(t, nil) // nobody answers a read
	c := testConn(t, b, Config{Host: "h"})
	it := &pb.Item{ItemId: 1, Address: "1/1/1:DPT_Value_2_Count", WireType: pb.WireType_INT16, BitIndex: -1}
	vals, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil || vals[0].GetQuality() != drv.QualityBad {
		t.Fatalf("no telegram ever: %v, quality %d", err, vals[0].GetQuality())
	}
	b.telegram(t, "1/1/1", bytesOf(t, "DPT_Value_2_Count", 3))
	c.mu.Lock()
	c.state[ga(t, "1/1/1")].lastRead = time.Time{}
	c.mu.Unlock()
	if _, err := c.ask(context.Background(), ga(t, "1/1/1")); err != nil { // a refresh nobody answers
		t.Fatal(err)
	}
	vals, _ = c.Read(context.Background(), []*pb.Item{it})
	if v, _ := drv.FromValue(vals[0]); vals[0].GetQuality() != drv.QualityGood || v != int64(3) {
		t.Fatalf("after an unanswered refresh: %v quality %d", v, vals[0].GetQuality())
	}
}

func TestPolicyOfTakesTheConnectionsUnlessThePointSays(t *testing.T) {
	cfg := Config{Host: "h"}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	p, err := cfg.policyOf(&pb.Item{})
	if err != nil || !p.readAtStart || p.refresh != refreshIfSilent || p.every != time.Hour {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	p, err = cfg.policyOf(&pb.Item{OptionsJson: `{"readAtStart":"no","refresh":"every","refreshMinutes":5}`})
	if err != nil || p.readAtStart || p.refresh != refreshEvery || p.every != 5*time.Minute {
		t.Fatalf("the point's own: %+v %v", p, err)
	}
	p, err = cfg.policyOf(&pb.Item{OptionsJson: `{"readAtStart":"connection","refresh":"connection"}`})
	if err != nil || !p.readAtStart || p.refresh != refreshIfSilent {
		t.Fatalf("as the connection: %+v %v", p, err)
	}
	for _, bad := range []string{`{"refresh":"sometimes"}`, `{"refreshMinutes":1441}`, `{"readAtStart":"maybe"}`, `nope`} {
		if _, err := cfg.policyOf(&pb.Item{OptionsJson: bad}); err == nil {
			t.Fatalf("%s was taken", bad)
		}
	}
	for _, bad := range []Config{{Host: "h", Refresh: "always"}, {Host: "h", RefreshMinutes: 2000}, {Host: "h", ReadsPerSecond: 100}} {
		if err := bad.check(); err == nil {
			t.Fatalf("%+v was taken", bad)
		}
	}
}

func TestRefreshIsDueAsItsPolicySays(t *testing.T) {
	t0 := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	hour := policy{refresh: refreshIfSilent, every: time.Hour}
	every := policy{refresh: refreshEvery, every: 10 * time.Minute}
	never := policy{refresh: refreshNever, every: time.Minute}
	s := &groupState{since: t0, at: t0.Add(50 * time.Minute)}
	if refreshDue(s, hour, t0.Add(100*time.Minute)) {
		t.Fatal("silent for 50 minutes is not an hour")
	}
	if !refreshDue(s, hour, t0.Add(111*time.Minute)) {
		t.Fatal("silent for an hour is due")
	}
	if !refreshDue(s, every, t0.Add(10*time.Minute)) || refreshDue(s, never, t0.Add(1000*time.Hour)) {
		t.Fatal("every 10 minutes is due after 10 telegrams or not; never is never")
	}
	s.lastRead = t0.Add(105 * time.Minute)
	if refreshDue(s, hour, t0.Add(111*time.Minute)) || refreshDue(s, every, t0.Add(110*time.Minute)) {
		t.Fatal("a read counts as the refresh")
	}
	s.policies = map[int][]policy{1: {never}, 2: {every}}
	if !due(s, t0.Add(116*time.Minute)) {
		t.Fatal("any subscription's policy makes it due")
	}
}

func TestAWriteIsTheGroupsValueAtOnce(t *testing.T) {
	b := newFakeBus(t, nil)
	c := testConn(t, b, Config{Host: "h"})
	it := &pb.Item{ItemId: 1, Address: "1/2/3:DPT_Value_2_Count", WireType: pb.WireType_INT16, BitIndex: -1}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(1, int64(-300), 0)}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("%v %v", st, err)
	}
	vals, _ := c.Read(context.Background(), []*pb.Item{it})
	if v, _ := drv.FromValue(vals[0]); v != int64(-300) || b.count(t, "1/2/3") != 0 {
		t.Fatalf("read back %v after %d bus reads", v, b.count(t, "1/2/3"))
	}
}
