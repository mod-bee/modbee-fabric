package iec103server

import (
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// An indication's change goes out with the time core has for it (when its value was read), not when the server got it.
func TestAnEventHasItsChangesTime(t *testing.T) {
	s, _, _, got := station(t, Config{Compatibility: 3})
	at := time.Now().Add(-3 * time.Second).Truncate(time.Millisecond)
	s.SetValues([]northbound.Value{{ID: "trip", V: true, Q: 192, T: at.UnixMilli()}})
	a := wait(t, got, func(a *iec103.ASDU) bool { return a.Cause == iec103.CauseSpontaneous && a.Inf == 68 })
	tt, ok := a.Body.(iec103.TimeTagged)
	if !ok {
		t.Fatalf("the event is %T", a.Body)
	}
	// CP32Time2a holds the time of day (hours, minutes, milliseconds; decoded in year 1): compare the times of day.
	ofDay := func(t time.Time) int64 {
		u := t.UTC()
		return int64(u.Hour())*3600000 + int64(u.Minute())*60000 + int64(u.Second())*1000 + int64(u.Nanosecond()/1e6)
	}
	d := (ofDay(tt.Time.Time) - ofDay(at) + 86400000) % 86400000
	if d > 20 && d < 86400000-20 {
		t.Fatalf("event time %v, want the change's %v", tt.Time.Time.Format("15:04:05.000"), at.UTC().Format("15:04:05.000"))
	}
}
