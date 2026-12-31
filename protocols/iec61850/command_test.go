// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const control = domain + "/GGIO1.SPCSO1[CO]"

// step runs one step and returns every event it told.
func step(t *testing.T, c drv.Conn, s pb.CommandStep, v bool, handle string, o *pb.CommandOptions) []*pb.CommandEvent {
	t.Helper()
	if o == nil {
		o = &pb.CommandOptions{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second+drv.Follow(o, 0))
	defer cancel()
	var out []*pb.CommandEvent
	err := c.(drv.Stepper).Step(ctx, &pb.CommandRequest{Step: s, Handle: handle, Options: o,
		Command: &pb.WriteItem{Item: item(1, control, pb.WireType_BOOL, ""), Value: drv.ToValue(1, v, 0)}},
		func(e *pb.CommandEvent) error { out = append(out, e); return nil })
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return out
}

func stages(es []*pb.CommandEvent) string {
	s := ""
	for _, e := range es {
		s += e.GetStage().String() + " "
		if c := e.GetCause(); c != nil {
			s += c.GetScheme() + "/" + c.GetCode() + " "
		}
	}
	return s
}

func want(t *testing.T, what string, es []*pb.CommandEvent, stagesWanted string) {
	t.Helper()
	if got := stages(es); got != stagesWanted+" " {
		t.Fatalf("%s: %s(want %s)", what, got, stagesWanted)
	}
}

// A device that travels longer than the write waits is neither refused nor cancelled: the write is taken, its end open.
func TestASlowDeviceIsNotCancelled(t *testing.T) {
	var cancels atomic.Int32
	_, addr, _ := controlServer(t, iec.CtlModelSBOEnhanced, iec.ControlHandler{
		OnExecute: func(ctx context.Context, _ iec.ControlRequest) error {
			select {
			case <-time.After(3 * time.Second):
			case <-ctx.Done():
			}
			return nil
		},
		OnCancel: func(context.Context, iec.ControlRequest) error { cancels.Add(1); return nil },
	})
	c := dial(t, addr, nil)
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	st, err := c.Write(ctx, []*pb.WriteItem{{Item: item(1, control, pb.WireType_BOOL, ""), Value: drv.ToValue(1, true, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	if !st[0].GetOk() || !st[0].GetPending() {
		t.Fatalf("a device still travelling answered %v", st[0])
	}
	time.Sleep(200 * time.Millisecond)
	if n := cancels.Load(); n != 0 {
		t.Fatalf("the moving device was sent %d cancels", n)
	}
}

// Select, then operate, each on its own: the same control number and originator in both, the end told by the device.
func TestSelectThenOperate(t *testing.T) {
	for _, model := range []iec.CtlModel{iec.CtlModelSBONormal, iec.CtlModelSBOEnhanced} {
		t.Run(model.String(), func(t *testing.T) {
			_, addr, got := controlServer(t, model, iec.ControlHandler{OnExecute: func(context.Context, iec.ControlRequest) error {
				time.Sleep(300 * time.Millisecond)
				return nil
			}})
			c := dial(t, addr, nil)
			o := &pb.CommandOptions{Origin: pb.CommandOrigin_REMOTE_PERSON, Ident: "alice", InterlockCheck: pb.Choice_YES, FollowMs: 3000}
			sel := step(t, c, pb.CommandStep_SELECT, true, "", o)
			want(t, "select", sel, "SELECTED")
			if !sel[0].GetDeviceHeld() || sel[0].GetHandle() == "" {
				t.Fatalf("the selection is %v", sel[0])
			}
			if len(*got) != 0 {
				t.Fatal("a select operated")
			}
			wrong := step(t, c, pb.CommandStep_OPERATE, false, sel[0].GetHandle(), o)
			want(t, "operate of the other value", wrong, "FAILED driver/mismatch")
			end := "ACCEPTED FINISHED"
			if model == iec.CtlModelSBONormal {
				end = "ACCEPTED"
			}
			want(t, "operate", step(t, c, pb.CommandStep_OPERATE, true, sel[0].GetHandle(), o), end)
			want(t, "a second operate", step(t, c, pb.CommandStep_OPERATE, true, sel[0].GetHandle(), o), "FAILED driver/not-selected")
			if len(*got) != 1 {
				t.Fatalf("%d operates", len(*got))
			}
			r := (*got)[0]
			if r.Origin.OrCat != iec.OrCat(3) || string(r.Origin.OrIdent) != "alice" || r.Check&iec.CheckInterlockCheck == 0 || r.Test {
				t.Fatalf("the server received %+v", r)
			}
		})
	}
}

// A cancelled selection is let go in the device, which then takes another client's.
func TestCancelLetsTheSelectionGo(t *testing.T) {
	_, addr, got := demoServer(t, iec.CtlModelSBOEnhanced)
	a, b := dial(t, addr, nil), dial(t, addr, nil)
	sel := step(t, a, pb.CommandStep_SELECT, true, "", nil)
	want(t, "select", sel, "SELECTED")
	want(t, "another client's select", step(t, b, pb.CommandStep_SELECT, true, "", nil), "FAILED iec61850/"+strconv.Itoa(int(iec.AddCauseObjectAlreadySelected)))
	want(t, "cancel", step(t, a, pb.CommandStep_CANCEL, true, sel[0].GetHandle(), nil), "CANCELLED")
	want(t, "operate after the cancel", step(t, a, pb.CommandStep_OPERATE, true, sel[0].GetHandle(), nil), "FAILED driver/not-selected")
	want(t, "the other's select now", step(t, b, pb.CommandStep_SELECT, true, "", nil), "SELECTED")
	if len(*got) != 0 {
		t.Fatalf("%d operates", len(*got))
	}
}

// A refusal carries the device's own cause; a command it took and could not finish fails with the cause of its end.
func TestARefusalCarriesItsCause(t *testing.T) {
	refuse := func(a iec.AddCause) error { return &iec.ControlError{Operation: "operate", AddCause: a} }
	_, addr, _ := controlServer(t, iec.CtlModelDirectEnhanced, iec.ControlHandler{
		CheckInterlock: func(context.Context, iec.ControlRequest) error { return refuse(iec.AddCauseBlockedByInterlocking) },
		OnExecute: func(context.Context, iec.ControlRequest) error {
			time.Sleep(200 * time.Millisecond)
			return refuse(iec.AddCauseTimeLimit)
		},
	})
	c := dial(t, addr, nil)
	interlocked := step(t, c, pb.CommandStep_OPERATE, true, "", &pb.CommandOptions{InterlockCheck: pb.Choice_YES})
	want(t, "interlocked", interlocked, "FAILED iec61850/"+strconv.Itoa(int(iec.AddCauseBlockedByInterlocking)))
	late := step(t, c, pb.CommandStep_OPERATE, true, "", &pb.CommandOptions{InterlockCheck: pb.Choice_NO, FollowMs: 3000})
	want(t, "stuck on the way", late, "ACCEPTED FAILED iec61850/"+strconv.Itoa(int(iec.AddCauseTimeLimit)))
	st := write(t, c, item(1, control, pb.WireType_BOOL, `{"interlockCheck":"yes"}`), true)
	if st.GetOk() || st.GetCause().GetCode() != strconv.Itoa(int(iec.AddCauseBlockedByInterlocking)) {
		t.Fatalf("the write answered %v", st)
	}
}

// Who commands is told honestly, unless the point says otherwise.
func TestTheOriginatorIsWhoCommands(t *testing.T) {
	_, addr, got := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	for _, o := range []pb.CommandOrigin{pb.CommandOrigin_SITE_PERSON, pb.CommandOrigin_SITE_AUTOMATIC, pb.CommandOrigin_REMOTE_AUTOMATIC} {
		want(t, o.String(), step(t, c, pb.CommandStep_OPERATE, true, "", &pb.CommandOptions{Origin: o}), "ACCEPTED")
	}
	for i, n := range []iec.OrCat{2, 5, 6} {
		if (*got)[i].Origin.OrCat != n {
			t.Errorf("originator %d, want %d", (*got)[i].Origin.OrCat, n)
		}
	}
}

// A device switched to local says so in its refusal, whichever cause it gives.
func TestALocalDeviceSaysSo(t *testing.T) {
	srv, addr, _ := controlServer(t, iec.CtlModelDirectNormal, iec.ControlHandler{OnOperate: func(context.Context, iec.ControlRequest) error {
		return &iec.ControlError{Operation: "operate", AddCause: iec.AddCauseBlocked}
	}})
	c := dial(t, addr, nil)
	for _, place := range []string{"", "local"} {
		srv.SetValue(context.Background(), domain+"/LLN0$ST$Loc$stVal", mms.NewBoolean(place == "local"))
		es := step(t, c, pb.CommandStep_OPERATE, true, "", nil)
		want(t, "operate", es, "FAILED iec61850/2")
		if got := es[0].GetCause().GetPlace(); got != place {
			t.Errorf("control is said to be at %q, want %q", got, place)
		}
	}
}
