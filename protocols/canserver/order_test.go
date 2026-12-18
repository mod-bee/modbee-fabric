package canserver

import (
	"testing"
	"time"

	"github.com/otfabric/go-canbus"
)

// Received values reach core in the order they came, however long core takes over one: the newest is the one kept.
func TestReceivedValuesReachCoreInOrder(t *testing.T) {
	_, w, _, peer := start(t, testConfig())
	w.mu.Lock()
	w.slow = func(tag string, v any) time.Duration {
		if tag == "t6" && v == int64(-100) {
			return 300 * time.Millisecond
		}
		return 0
	}
	w.mu.Unlock()
	for _, b := range [][]byte{{0x9C, 0xFF, 10, 0}, {0xCE, 0xFF, 10, 0}} { // t6 -100, then -50
		f, _ := canbus.NewStandard(0x310, b)
		if err := peer.Send(t.Context(), &f); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(600 * time.Millisecond)
	var t6 []any
	for _, g := range w.wait(t, 1) {
		if g.tag == "t6" {
			t6 = append(t6, g.value)
		}
	}
	if len(t6) == 0 || t6[len(t6)-1] != int64(-50) {
		t.Fatalf("core took t6 as %v, want -50 last", t6)
	}
}
