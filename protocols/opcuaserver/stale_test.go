package opcuaserver

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-opcua/ua"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// When core's live values stop, a good value reads Uncertain_LastUsableValue with its value; core's next values
// make it good again. A value already bad stays as it was.
func TestValuesAreLastUsableWhileCoreIsAway(t *testing.T) {
	r := newRig(t)
	c := r.trusted(t, "val")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now().UnixMilli()
	r.core.live <- []northbound.Value{{ID: "t1", V: 12.5, Q: 192, T: now}, {ID: "t2", V: true, Q: 522, T: now}}
	read := func(path string) *ua.DataValue {
		t.Helper()
		dv, err := c.ReadValue(ctx, node(r, path))
		if err != nil {
			t.Fatal(err)
		}
		return dv
	}
	waitStatus := func(path string, want ua.StatusCode) *ua.DataValue {
		t.Helper()
		for {
			dv := read(path)
			if dv.Status == want {
				return dv
			}
			if ctx.Err() != nil {
				t.Fatalf("%s reads %v, want %v", path, dv.Status, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitStatus("Pump/speed", ua.StatusOK)
	r.core.drop <- struct{}{}
	dv := waitStatus("Pump/speed", ua.StatusUncertainLastUsableValue)
	if dv.Value.Value() != 12.5 || dv.SourceTimestamp.UnixMilli() != now {
		t.Errorf("the held value: %v at %v, want 12.5 at its own time", dv.Value.Value(), dv.SourceTimestamp)
	}
	if st := read("Pump/running").Status; st != ua.StatusBadNotConnected {
		t.Errorf("a value already not connected reads %v", st)
	}
	r.core.live <- []northbound.Value{{ID: "t1", V: 13.0, Q: 192, T: time.Now().UnixMilli()}}
	if dv := waitStatus("Pump/speed", ua.StatusOK); dv.Value.Value() != 13.0 {
		t.Errorf("after core came back: %v", dv.Value.Value())
	}
}
