// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/link"
)

func readOne(t *testing.T, m *client.Client, group uint8, index uint32) app.Value {
	t.Helper()
	r, err := m.Read(ctx(t), app.IndexRange(app.GV(group, 0), index, index))
	if err != nil {
		t.Fatal(err)
	}
	return byKey(r.Measurements())[fmt.Sprintf("g%d/%d", group, index)]
}

// TestFreezeAndClearAndFreezeAtTime: freeze-and-clear copies the counter into its frozen counter and clears the
// outstation's counter (the tag's next value is the counter again); a freeze at a time happens then.
func TestFreezeAndClearAndFreezeAtTime(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	m := dialMaster(t, s, 10)
	if err := m.Freeze(ctx(t), true, false, app.AllObjects(app.GV(20, 0))); err != nil {
		t.Fatal(err)
	}
	if v := readOne(t, m, 21, 0).(app.Counter); v.Value != 41 {
		t.Errorf("frozen counter %+v", v)
	}
	if v := readOne(t, m, 20, 0).(app.Counter); v.Value != 0 {
		t.Errorf("counter after freeze-and-clear %+v", v)
	}
	s.SetValues([]northbound.Value{{ID: "strokes", V: 50.0, Q: 192}})
	if v := readOne(t, m, 20, 0).(app.Counter); v.Value != 50 {
		t.Errorf("counter after the tag changed %+v", v)
	}
	if err := m.FreezeAtTime(ctx(t), s.stations[10].srv.Now().Add(300*time.Millisecond), 0, app.AllObjects(app.GV(20, 0))); err != nil {
		t.Fatal(err)
	}
	if v := readOne(t, m, 21, 0).(app.Counter); v.Value != 41 {
		t.Errorf("frozen before its time: %+v", v)
	}
	deadline := time.Now().Add(3 * time.Second)
	for readOne(t, m, 21, 0).(app.Counter).Value != 50 {
		if time.Now().After(deadline) {
			t.Fatal("the freeze at a time did not happen")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestAssignClassAndDeadbandWrite: a master moves a point to another class, and writes its deadband (g34).
func TestAssignClassAndDeadbandWrite(t *testing.T) {
	s := startServer(t, baseConfig(), &fakeCore{})
	m := dialMaster(t, s, 10)
	if _, err := m.IntegrityPoll(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if err := m.AssignClass(ctx(t), 3, app.IndexRange(app.GV(30, 0), 0, 0)); err != nil {
		t.Fatal(err)
	}
	s.SetValues([]northbound.Value{{ID: "psi", V: 15.0, Q: 192}})
	r, _ := m.EventPoll(ctx(t), 1)
	if _, ok := byKey(r.Measurements())["eg32/0"]; ok {
		t.Error("an event in class 1 after the point moved to class 3")
	}
	r, _ = m.EventPoll(ctx(t), 3)
	if _, ok := byKey(r.Measurements())["eg32/0"]; !ok {
		t.Errorf("no class 3 event: %+v", r.Measurements())
	}
	w, err := m.Write(ctx(t), app.Ranged(app.GV(34, 3), 0, app.AnalogDeadband{Value: 10}))
	if err != nil || w.IIN&app.IINParameterError != 0 {
		t.Fatalf("deadband write: %v %v", w, err)
	}
	if v := readOne(t, m, 34, 0).(app.AnalogDeadband); v.Value != 10 {
		t.Errorf("deadband read back %+v", v)
	}
	s.SetValues([]northbound.Value{{ID: "psi", V: 20.0, Q: 192}}) // 5 < 10: no event
	r, _ = m.EventPoll(ctx(t), 3)
	if _, ok := byKey(r.Measurements())["eg32/0"]; ok {
		t.Error("a change within the written deadband made an event")
	}
	s.SetValues([]northbound.Value{{ID: "psi", V: 40.0, Q: 192}})
	r, _ = m.EventPoll(ctx(t), 3)
	if v, ok := byKey(r.Measurements())["eg32/0"].(app.Analog); !ok || v.Value != 40 {
		t.Errorf("a change past the written deadband: %+v", r.Measurements())
	}
}

// TestEventBufferOverflow: past the event buffer the oldest events go and the master is told (IIN2.3); once it has
// read what is left, the indication clears.
func TestEventBufferOverflow(t *testing.T) {
	cfg := baseConfig()
	cfg.EventLimit = 3
	s := startServer(t, cfg, &fakeCore{})
	m := dialMaster(t, s, 10)
	if _, err := m.IntegrityPoll(ctx(t)); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		s.SetValues([]northbound.Value{{ID: "psi", V: 100.0 + float64(10*i), Q: 192}})
	}
	r, err := m.EventPoll(ctx(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range r.Measurements() {
		if x.Event && x.GV.Group() == 32 {
			n++
		}
	}
	if r.IIN&app.IINEventBufferOverflow == 0 || n != 3 {
		t.Errorf("overflow: IIN %v, %d analog events (the buffer holds 3)", r.IIN, n)
	}
	r, _ = m.EventPoll(ctx(t), 1)
	if r.IIN&app.IINEventBufferOverflow != 0 {
		t.Errorf("the overflow is still indicated after the master read the events: %v", r.IIN)
	}
}

// TestBroadcastNoAckAndPatternControl: a broadcast control, a direct operate without acknowledgement and a pattern
// control block all reach core's write path; the next response says a broadcast was taken (IIN1.0).
func TestBroadcastNoAckAndPatternControl(t *testing.T) {
	core := &fakeCore{}
	s := startServer(t, baseConfig(), core)
	m := dialMaster(t, s, 10)
	if err := m.Broadcast(ctx(t), link.BroadcastNoConfirm, app.FuncDirectOperateNoAck, app.Ranged(app.G12V1, 0, app.CROB{Op: app.OpLatchOn, Count: 1})); err != nil {
		t.Fatal(err)
	}
	waitWrites(t, core, "start=true by 1")
	r, err := m.Read(ctx(t), app.IndexRange(app.GV(1, 0), 0, 0))
	if err != nil || r.IIN&app.IINBroadcast == 0 {
		t.Errorf("IIN1.0 after the broadcast: %v %v", r, err)
	}
	if _, err := m.Operate(ctx(t), client.DirectOperateNoAck, client.CROB(0, app.OpLatchOff, 0, 0)); err != nil {
		t.Fatal(err)
	}
	waitWrites(t, core, "start=false by 1")
	// The pattern: outputs 0 and 1, only 0 set in the mask (1 is not writable and must not be touched).
	pcb := app.Counted(app.G12V2, app.CROB{Op: app.OpLatchOn, Count: 1})
	mask := app.Ranged(app.G12V3, 0, app.Binary{Value: true}, app.Binary{})
	res, err := m.Request(ctx(t), app.FuncDirectOperate, pcb, mask)
	if err != nil {
		t.Fatal(err)
	}
	if h := res.Headers(); len(h) == 0 || h[0].Objects[0].Value.(app.CROB).Status != app.StatusSuccess {
		t.Errorf("pattern control echo %v", h)
	}
	waitWrites(t, core, "start=true by 1")
}

func waitWrites(t *testing.T, core *fakeCore, want ...string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got []string
	for time.Now().Before(deadline) {
		got = append(got, core.taken()...)
		if len(got) >= len(want) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("writes %v, want %v", got, want)
	}
}

// TestSelfAddress: with the self address on, a request to 0xFFFC is answered by the outstation, from its own
// address; without it, it is not. The request is a raw link frame: go-dnp3's master does not send to 0xFFFC.
func TestSelfAddress(t *testing.T) {
	for _, on := range []bool{true, false} {
		cfg := baseConfig()
		cfg.SelfAddress = on
		s := startServer(t, cfg, &fakeCore{})
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", s.Port()))
		if err != nil {
			t.Fatal(err)
		}
		req := app.Fragment{Control: app.SingleControl(0), Function: app.FuncRead, Headers: []app.Header{app.AllObjects(app.GV(60, 1))}}
		data, _ := req.Encode()
		f := link.Frame{Dir: true, Function: link.PrimaryUnconfirmedUserData, Dest: link.SelfAddress, Src: 1, Data: append([]byte{0xC0}, data...)}
		raw, err := f.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(raw); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		got, err := link.NewReader(c).ReadFrame()
		_ = c.Close()
		if on && (err != nil || got.Src != 10 || got.Dest != 1 || len(got.Data) < 3) {
			t.Errorf("self address on: %v %v", got, err)
		}
		if !on && err == nil {
			t.Errorf("self address off, answered: %v", got)
		}
	}
}
