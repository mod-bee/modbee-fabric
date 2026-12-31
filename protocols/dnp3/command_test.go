// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/otfabric/go-dnp3/app"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// step runs one step on a point and returns the stages it told, with their causes.
func step(t *testing.T, c *conn, s pb.CommandStep, it *pb.Item, v *pb.Value, handle string, follow time.Duration) (string, *pb.CommandEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second+follow)
	defer cancel()
	o := &pb.CommandOptions{FollowMs: uint32(follow.Milliseconds())}
	told := ""
	var last *pb.CommandEvent
	err := c.Step(drv.WithOptions(ctx, o), &pb.CommandRequest{Step: s, Handle: handle, Options: o, Command: &pb.WriteItem{Item: it, Value: v}},
		func(e *pb.CommandEvent) error {
			if told != "" {
				told += " "
			}
			told += e.GetStage().String()
			if x := e.GetCause(); x != nil {
				told += " " + x.GetScheme() + "/" + x.GetCode() + x.GetPlace()
			}
			last = e
			return nil
		})
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return told, last
}

func plantConn(t *testing.T, control string) (*plant, *conn) {
	t.Helper()
	p, port := plantAt(t)
	return p, dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":1500,"control":%q}`, port, control))
}

// A control the outstation took, whose output does not (yet) report its new state, is pending: never plain success.
func TestAControlWithoutItsStatusIsPending(t *testing.T) {
	p, c := plantConn(t, "select-operate")
	status := func(it *pb.Item, v *pb.Value) *pb.WriteStatus {
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: v}})
		if err != nil {
			t.Fatal(err)
		}
		return st[0]
	}
	if st := status(item(1, "bo:0", pb.WireType_BOOL), on); !st.GetOk() || st.GetPending() {
		t.Errorf("a latch reported: %v", st)
	}
	for _, o := range []string{`{"operation":"pulse"}`, `{"operation":"trip-close"}`} {
		if st := status(opts(item(1, "bo:0", pb.WireType_BOOL), o), on); !st.GetOk() || !st.GetPending() {
			t.Errorf("%s: %v", o, st)
		}
	}
	p.mu.Lock()
	p.stuck = true
	p.mu.Unlock()
	if st := status(item(1, "bo:0", pb.WireType_BOOL), off); !st.GetOk() || !st.GetPending() {
		t.Errorf("a latch that is not reported: %v", st)
	}
}

func TestSelectOperateCancel(t *testing.T) {
	p, c := plantConn(t, "select-operate")
	it := item(1, "bo:0", pb.WireType_BOOL)
	got, sel := step(t, c, pb.CommandStep_SELECT, it, on, "", 0)
	if got != "SELECTED" || sel.GetDeviceHeld() || sel.GetHandle() == "" {
		t.Fatalf("%s %v", got, sel)
	}
	if n := p.operated(); n != 0 {
		t.Fatalf("a select operated %d times", n)
	}
	read(t, c, it) // what comes between a select and its operate does not take the selection away
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, off, sel.GetHandle(), 0); got != "FAILED driver/mismatch" {
		t.Errorf("another value: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, on, sel.GetHandle(), 0); got != "ACCEPTED FINISHED" {
		t.Errorf("operate: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, on, sel.GetHandle(), 0); got != "FAILED driver/not-selected" {
		t.Errorf("a second operate: %s", got)
	}
	_, sel = step(t, c, pb.CommandStep_SELECT, it, off, "", 0)
	if got, _ := step(t, c, pb.CommandStep_CANCEL, it, off, sel.GetHandle(), 0); got != "CANCELLED" {
		t.Errorf("cancel: %s", got)
	}
	if n := p.operated(); n != 1 {
		t.Errorf("operated %d times", n)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, opts(item(1, "bo:0", pb.WireType_BOOL), `{"operation":"trip-close"}`), off, "", time.Second); got != "ACCEPTED" {
		t.Errorf("a trip tells no end: %s", got)
	}
}

// A refusal carries the outstation's status, and says where control is when that is why.
func TestARefusalCarriesItsStatus(t *testing.T) {
	p, c := plantConn(t, "direct")
	p.mu.Lock()
	p.refuses = app.StatusLocal
	p.mu.Unlock()
	it := item(1, "bo:0", pb.WireType_BOOL)
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, on, "", 0); got != "FAILED dnp3/7local" {
		t.Errorf("in local: %s", got)
	}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: on}})
	if err != nil || st[0].GetOk() || st[0].GetCause().GetCode() != "7" {
		t.Errorf("a write in local: %v %v", st, err)
	}
	if got, _ := step(t, c, pb.CommandStep_SELECT, opts(item(1, "bo:0", pb.WireType_BOOL), `{"mode":"select-operate"}`), on, "", 0); got != "FAILED dnp3/7local" {
		t.Errorf("a select in local: %s", got)
	}
}
