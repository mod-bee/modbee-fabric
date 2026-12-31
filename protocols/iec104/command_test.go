// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// step runs one step on a point and returns the stages it told, with their causes.
func step(t *testing.T, c drv.Conn, s pb.CommandStep, it *pb.Item, v any, handle string, follow time.Duration) (string, *pb.CommandEvent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second+follow)
	defer cancel()
	o := &pb.CommandOptions{FollowMs: uint32(follow.Milliseconds())}
	told := ""
	var last *pb.CommandEvent
	err := c.(drv.Stepper).Step(drv.WithOptions(ctx, o), &pb.CommandRequest{Step: s, Handle: handle, Options: o,
		Command: &pb.WriteItem{Item: it, Value: drv.ToValue(1, v, 0)}}, func(e *pb.CommandEvent) error {
		if told != "" {
			told += " "
		}
		told += e.GetStage().String()
		if x := e.GetCause(); x != nil {
			told += " " + x.GetScheme() + "/" + x.GetCode()
		}
		last = e
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return told, last
}

// breaker reports a double point at 13 leaving its end at once and arriving after `travel`, then ends the command.
func breaker(ts *testStation, travel time.Duration, end asdu.DoubleState, negative bool) {
	ts.movesAs(func(s *server.Session, req *asdu.ASDU) {
		if o, ok := req.Objects[0].(asdu.DoubleCommand); !ok || o.Select || req.Cause != asdu.CauseActivation {
			return
		}
		go func() {
			_ = s.Send(s.Context(), asdu.New(asdu.CauseReturnRemote, 47, asdu.DoublePoint{IOA: 13, Value: asdu.DoubleIntermediate}))
			time.Sleep(travel)
			if negative {
				_ = s.Send(s.Context(), &asdu.ASDU{Type: req.Type, Cause: asdu.CauseActivationTerm, Negative: true, CommonAddr: 47, Objects: req.Objects})
				return
			}
			_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, 47, asdu.DoublePoint{IOA: 13, Value: end}))
			_ = s.Terminate(req)
		}()
	})
}

// A device on its way is told as such: the point between its ends, or silent, is not the state commanded.
func TestAWriteWithoutItsReturnInformationIsPending(t *testing.T) {
	ts := startStation(t)
	c := dialStation(t, ts.port(), nil)
	for name, moves := range map[string]func(*server.Session, *asdu.ASDU){
		"silent": func(*server.Session, *asdu.ASDU) {},
		"between its ends": func(s *server.Session, _ *asdu.ASDU) {
			_ = s.Send(s.Context(), asdu.New(asdu.CauseReturnRemote, 47, asdu.DoublePoint{IOA: 13, Value: asdu.DoubleIntermediate}))
		},
	} {
		ts.movesAs(moves)
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "47/13", pb.WireType_BOOL), Value: drv.ToValue(1, false, 0)}})
		if err != nil || !st[0].GetOk() || !st[0].GetPending() {
			t.Errorf("%s: %v %v", name, st, err)
		}
	}
	breaker(ts, 200*time.Millisecond, asdu.DoubleOff, false)
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "47/13", pb.WireType_BOOL), Value: drv.ToValue(1, false, 0)}})
	if err != nil || !st[0].GetOk() || st[0].GetPending() {
		t.Errorf("arrived: %v %v", st, err)
	}
}

// A command is followed to its end for as long as it is given, and a negative termination is a failure with its cause.
func TestACommandIsFollowedToItsEnd(t *testing.T) {
	ts := startStation(t)
	c := dialStation(t, ts.port(), nil)
	it := item(1, "47/13", pb.WireType_BOOL)
	breaker(ts, 3*time.Second, asdu.DoubleOff, false)
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, false, "", 5*time.Second); got != "ACCEPTED FINISHED" {
		t.Errorf("slow: %s", got)
	}
	breaker(ts, 200*time.Millisecond, asdu.DoubleOff, true)
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, true, "", 5*time.Second); got != "ACCEPTED FAILED iec60870/10" {
		t.Errorf("stuck: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, item(1, "47/99", pb.WireType_BOOL, `{"command":"single"}`), true, "", 0); got != "FAILED iec60870/7" {
		t.Errorf("refused: %s", got)
	}
}

// Select, operate and cancel on their own: S/E = 1, S/E = 0, a deactivation.
func TestSelectOperateCancel(t *testing.T) {
	ts := startStation(t)
	c := dialStation(t, ts.port(), nil)
	it := item(1, "47/13", pb.WireType_BOOL, `{"select":"yes"}`)
	got, sel := step(t, c, pb.CommandStep_SELECT, it, false, "", 0)
	if got != "SELECTED" || !sel.GetDeviceHeld() || sel.GetHandle() == "" {
		t.Fatalf("%s %v", got, sel)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, true, sel.GetHandle(), 0); got != "FAILED driver/mismatch" {
		t.Errorf("another value: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, false, sel.GetHandle(), 0); got != "ACCEPTED FINISHED" {
		t.Errorf("operate: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, it, false, sel.GetHandle(), 0); got != "FAILED driver/not-selected" {
		t.Errorf("a second operate: %s", got)
	}
	_, sel = step(t, c, pb.CommandStep_SELECT, it, true, "", 0)
	if got, _ := step(t, c, pb.CommandStep_CANCEL, it, true, sel.GetHandle(), 0); got != "CANCELLED" {
		t.Errorf("cancel: %s", got)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	seen := ""
	for _, a := range ts.commands {
		o := a.Objects[0].(asdu.DoubleCommand)
		seen += map[bool]string{true: "S", false: "E"}[o.Select] + a.Cause.String() + ";"
	}
	want := "S" + asdu.CauseActivation.String() + ";E" + asdu.CauseActivation.String() + ";S" + asdu.CauseActivation.String() + ";S" + asdu.CauseDeactivation.String() + ";"
	if seen != want {
		t.Errorf("the station saw %s, want %s", seen, want)
	}
	// A point commanded directly has no selection on the station.
	if got, sel := step(t, c, pb.CommandStep_SELECT, item(1, "47/13", pb.WireType_BOOL, `{"select":"no"}`), true, "", 0); got != "SELECTED" || sel.GetDeviceHeld() {
		t.Errorf("direct: %s %v", got, sel)
	}
}

// unanswered: the station says nothing.
const unanswered = asdu.Cause(63)

// A cancel is confirmed with the cause 9, or by some stations with 7. An answer that says neither, and none at all, leave
// that one command unknown: the line and its other points stand, and the station is asked nothing more at that address
// until the answer came.
func TestACancelAnsweredItsOwnWayCostsNoLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		asked asdu.Cause
		as    asdu.Cause
		sel   string
		can   string
	}{
		{"9", asdu.CauseDeactivation, asdu.CauseDeactivationCon, "SELECTED", "CANCELLED"},
		{"7", asdu.CauseDeactivation, asdu.CauseActivationCon, "SELECTED", "CANCELLED"},
		{"5", asdu.CauseDeactivation, asdu.CauseRequest, "SELECTED", "FAILED driver/no-answer"},
		{"no answer", asdu.CauseDeactivation, unanswered, "SELECTED", "FAILED driver/no-answer"},
		{"a select with 9", asdu.CauseActivation, asdu.CauseDeactivationCon, "FAILED driver/no-answer", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := startStation(t)
			c := dialStation(t, ts.port(), map[string]any{"timeoutMs": 500})
			it := item(1, "47/13", pb.WireType_BOOL, `{"select":"yes"}`)
			ts.answering(tc.asked, tc.as)
			got, sel := step(t, c, pb.CommandStep_SELECT, it, true, "", 0)
			if got != tc.sel {
				t.Fatalf("select: %s", got)
			}
			if tc.can != "" {
				if got, _ := step(t, c, pb.CommandStep_CANCEL, it, true, sel.GetHandle(), 0); got != tc.can {
					t.Fatalf("cancel: %s", got)
				}
			}
			time.Sleep(1200 * time.Millisecond) // past the time after which the line was ended
			ts.answering(0, 0)
			if st := writeOne(c, item(2, "47/12", pb.WireType_BOOL), drv.ToValue(2, true, 0)); !st.GetOk() {
				t.Errorf("another point: %s", st.GetError())
			}
			if err := c.(interface{ Failed() <-chan error }); err != nil {
				select {
				case e := <-err.Failed():
					t.Errorf("the line ended: %v", e)
				default:
				}
			}
			want := "FAILED driver/refused"
			if tc.can == "CANCELLED" {
				want = "SELECTED"
			}
			if got, _ := step(t, c, pb.CommandStep_SELECT, it, true, "", 0); got != want {
				t.Errorf("selected again: %s, want %s", got, want)
			}
		})
	}
}
