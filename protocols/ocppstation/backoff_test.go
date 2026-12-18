package ocppstation

import (
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/ocpptest"
)

// A session the central system accepted puts the wait before the next connection back at its start: a station that
// the central system drops now and then after accepting it does not wait longer each time.
func TestAnAcceptedSessionStartsTheWaitAgain(t *testing.T) {
	first, last := retryFirst, retryLast
	retryFirst, retryLast = 100*time.Millisecond, 10*time.Second
	t.Cleanup(func() { retryFirst, retryLast = first, last })

	h := start(t, ocpp.V16)
	boots := func() int { return len(h.csms.Received("BootNotification")) }
	waitBoots := func(n int) time.Time {
		t.Helper()
		deadline := time.Now().Add(ocpptest.Timeout)
		for boots() < n {
			if time.Now().After(deadline) {
				t.Fatalf("%d BootNotifications, want %d", boots(), n)
			}
			time.Sleep(5 * time.Millisecond)
		}
		return time.Now()
	}
	waitBoots(1)
	for i := 2; i <= 6; i++ {
		// The station is in its accepted session (its StatusNotification follows the boot): drop it.
		deadline := time.Now().Add(ocpptest.Timeout)
		for len(h.csms.Received("StatusNotification")) < i-1 {
			if time.Now().After(deadline) {
				t.Fatalf("no StatusNotification in session %d", i-1)
			}
			time.Sleep(5 * time.Millisecond)
		}
		sess, ok := h.srv.Station("GW1")
		if !ok {
			t.Fatalf("session %d: GW1 not connected", i-1)
		}
		dropped := time.Now()
		_ = sess.Close()
		back := waitBoots(i).Sub(dropped)
		// Doubling would wait 100, 200, 400, 800, 1600 ms; each accepted session starts it again at 100 ms.
		if back > 600*time.Millisecond {
			t.Fatalf("reconnect %d took %v after the drop, want about %v", i-1, back, retryFirst)
		}
		t.Logf("reconnect %d: %v", i-1, back)
	}
}
