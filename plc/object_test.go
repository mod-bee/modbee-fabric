// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// stateful reports its node's state when told (its settings: "fail" makes Apply fail).
type stateful struct {
	env    Env
	mu     sync.Mutex
	fail   bool
	closed bool
	told   []string // "apply", "run", "stop" in their order (Runner)
}

func (s *stateful) Apply(_ context.Context, n *Node) error {
	var set struct {
		Fail bool `json:"fail"`
	}
	_ = n.SettingsInto(&set)
	s.mu.Lock()
	s.told = append(s.told, "apply")
	s.mu.Unlock()
	if set.Fail {
		return errors.New("the port is taken")
	}
	return nil
}
func (s *stateful) Changed([]Value) {}
func (s *stateful) Running(run bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.told = append(s.told, map[bool]string{true: "run", false: "stop"}[run])
}
func (s *stateful) history() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.told, " ")
}
func (s *stateful) Status() any { return nil }
func (s *stateful) Close()      { s.mu.Lock(); s.closed = true; s.mu.Unlock() }

var (
	statefulMu sync.Mutex
	statefuls  []*stateful
)

func init() {
	Register("test-stateful", func(env Env) Role {
		s := &stateful{env: env}
		statefulMu.Lock()
		statefuls = append(statefuls, s)
		statefulMu.Unlock()
		return s
	})
}

// objectConfig: a node whose object has the members of an MB_IO_DEVICE (eState an INT, sLastError a STRING(80)).
const objectConfig = `{"nodes":[
 {"id":"d1","name":"PN","type":"test-stateful","kind":"protocol","iface":"eth0","task":0,"settings":{%s},"lists":{},
  "object":{
   "xRunning":{"v":10,"name":"PLC1.Net.PN.xRunning","type":"BOOL","addr":100},
   "xError":{"v":11,"name":"PLC1.Net.PN.xError","type":"BOOL","addr":101},
   "eState":{"v":12,"name":"PLC1.Net.PN.eState","type":"INT","addr":102},
   "sLastError":{"v":13,"name":"PLC1.Net.PN.sLastError","type":"STRING","length":80,"addr":104},
   "udiErrors":{"v":14,"name":"PLC1.Net.PN.udiErrors","type":"UDINT","addr":188},
   "xConnected":{"v":15,"name":"PLC1.Net.PN.xConnected","type":"BOOL","addr":192},
   "xRun":{"v":16,"name":"PLC1.Net.PN.xRun","type":"BOOL","addr":193},
   "xEnable":{"v":17,"name":"PLC1.Net.PN.xEnable","type":"BOOL","addr":194},
   "xConfirmError":{"v":18,"name":"PLC1.Net.PN.xConfirmError","type":"BOOL","addr":195}}}
]}`

// objectWrites gathers the host's writes for a while, the newest value of each variable.
func objectWrites(t *testing.T, rt *runtimeSide, d time.Duration) map[int]any {
	t.Helper()
	got := map[int]any{}
	types := map[int]Type{10: BOOL, 11: BOOL, 12: INT, 13: STR, 14: UDINT, 15: BOOL, 16: BOOL}
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-rt.frames:
			if !ok {
				return got
			}
			if f.kind != KindWrites {
				continue
			}
			ws, err := DecodeValues(f.p)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range ws {
				v, err := Decode(types[w.V], w.Data)
				if err != nil {
					t.Fatalf("var %d: %v", w.V, err)
				}
				got[w.V] = v
			}
		case <-deadline:
			return got
		}
	}
}

func TestNodeObjects(t *testing.T) {
	a, b := net.Pipe()
	h := NewHost(a, "test", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Run(ctx) }()
	rt := &runtimeSide{t: t, c: b, frames: make(chan frame, 256)}
	go func() {
		defer close(rt.frames)
		for {
			k, p, err := ReadFrame(b)
			if err != nil {
				return
			}
			rt.frames <- frame{k, p}
		}
	}()
	defer b.Close()
	rt.next(KindHello)
	cfg := func(settings string) []byte { return []byte(fmt.Sprintf(objectConfig, settings)) }

	// a role that does not report: Running once it applied, its error members cleared
	rt.send(KindConfig, cfg(""))
	got := objectWrites(t, rt, 200*time.Millisecond)
	if got[10] != true || got[11] != false || got[12] != int64(StateRunning) || got[13] != "" || got[14] != uint64(0) {
		t.Fatalf("after Apply: %v", got)
	}
	if _, ok := got[15]; ok {
		t.Fatalf("xConnected written though nothing knows it: %v", got)
	}

	// it reports: only what changed is written
	statefulMu.Lock()
	s := statefuls[len(statefuls)-1]
	statefulMu.Unlock()
	lost := "the controller's frames stopped (data hold time)"
	ReportState(s.env, "", NodeState{State: StateRunning, Error: lost, Connected: Bool(false), Run: Bool(false)})
	got = objectWrites(t, rt, 200*time.Millisecond)
	if len(got) != 5 || got[11] != true || got[13] != lost || got[14] != uint64(1) || got[15] != false || got[16] != false {
		t.Fatalf("lost: %v", got)
	}
	// connected again: the error goes, sLastError keeps it, the count stays
	ReportState(s.env, "", NodeState{State: StateRunning, Connected: Bool(true), Run: Bool(true)})
	got = objectWrites(t, rt, 200*time.Millisecond)
	if len(got) != 3 || got[11] != false || got[15] != true || got[16] != true {
		t.Fatalf("back: %v", got)
	}
	// the same state again: nothing written
	ReportState(s.env, "", NodeState{State: StateRunning, Connected: Bool(true), Run: Bool(true)})
	if got = objectWrites(t, rt, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("the same state written again: %v", got)
	}

	// a cold start of another task: nothing; of the node's: every member again (the object is at its initial values)
	rt.send(KindReset, []byte{1})
	if got = objectWrites(t, rt, 100*time.Millisecond); len(got) != 0 {
		t.Fatalf("another task's cold start: %v", got)
	}
	rt.send(KindReset, []byte{0})
	got = objectWrites(t, rt, 200*time.Millisecond)
	if len(got) != 7 || got[10] != true || got[13] != lost || got[14] != uint64(1) || got[15] != true {
		t.Fatalf("after the cold start: %v", got)
	}

	// a configuration its role cannot apply: ERROR with the reason; the role reports, so the host does not cover it
	rt.send(KindConfig, cfg(`"fail":true`))
	got = objectWrites(t, rt, 200*time.Millisecond)
	if got[10] != false || got[11] != true || got[12] != int64(StateError) || got[13] != "the port is taken" || got[14] != uint64(2) {
		t.Fatalf("Apply failed: %v", got)
	}
	// a long error is cut to the STRING's length
	long := ""
	for len(long) < 120 {
		long += "é"
	}
	ReportState(s.env, "", NodeState{State: StateError, Error: long})
	got = objectWrites(t, rt, 200*time.Millisecond)
	if str, _ := got[13].(string); len(str) != 80 {
		t.Fatalf("sLastError %d bytes", len(str))
	}
}

// The program stops a node (xEnable FALSE: its role closed, DISABLED), starts it again (TRUE), and has a node with an
// error start again (a rising edge of xConfirmError).
func TestNodeObjectInputs(t *testing.T) {
	a, b := net.Pipe()
	h := NewHost(a, "test", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Run(ctx) }()
	rt := &runtimeSide{t: t, c: b, frames: make(chan frame, 256)}
	go func() {
		defer close(rt.frames)
		for {
			k, p, err := ReadFrame(b)
			if err != nil {
				return
			}
			rt.frames <- frame{k, p}
		}
	}()
	defer b.Close()
	rt.next(KindHello)
	newest := func() (*stateful, int) {
		statefulMu.Lock()
		defer statefulMu.Unlock()
		return statefuls[len(statefuls)-1], len(statefuls)
	}
	set := func(v int, on bool) {
		d, _ := Encode(BOOL, 0, on)
		rt.send(KindValues, EncodeValues([]Raw{{V: v, Data: d}}))
	}
	rt.send(KindConfig, []byte(fmt.Sprintf(objectConfig, "")))
	if got := objectWrites(t, rt, 200*time.Millisecond); got[12] != int64(StateRunning) {
		t.Fatalf("started: %v", got)
	}
	first, made := newest()
	set(17, true) // the program's copy: enabled, as declared
	set(18, false)

	set(17, false)
	got := objectWrites(t, rt, 200*time.Millisecond)
	if got[12] != int64(StateDisabled) || got[10] != false {
		t.Fatalf("disabled: %v", got)
	}
	first.mu.Lock()
	closed := first.closed
	first.mu.Unlock()
	if !closed {
		t.Fatal("the role of a disabled node was not closed")
	}
	// the same configuration again while disabled: it stays stopped
	rt.send(KindConfig, []byte(fmt.Sprintf(objectConfig, "")))
	if _, n := newest(); n != made {
		t.Fatalf("a disabled node was started by a configuration (%d roles)", n)
	}

	set(17, true)
	got = objectWrites(t, rt, 200*time.Millisecond)
	second, n := newest()
	if n != made+1 || got[12] != int64(StateRunning) || got[10] != true {
		t.Fatalf("enabled again: %d roles, %v", n, got)
	}

	// an error the role reports; the program confirms it: the role is made again, and the error goes when it reports
	ReportState(second.env, "", NodeState{State: StateRunning, Error: "lost", Connected: Bool(false)})
	objectWrites(t, rt, 100*time.Millisecond)
	set(18, true)
	time.Sleep(100 * time.Millisecond)
	third, n := newest()
	if n != made+2 || third == second {
		t.Fatalf("confirmed: %d roles", n)
	}
	got = objectWrites(t, rt, 200*time.Millisecond)
	if _, again := got[12]; got[11] != false || again { // RUNNING still: only the error goes
		t.Fatalf("after the confirmation: %v", got)
	}
	// no error now: another rising edge does nothing
	set(18, false)
	set(18, true)
	time.Sleep(100 * time.Millisecond)
	if _, n := newest(); n != made+2 {
		t.Fatalf("a confirmation without an error restarted the node (%d roles)", n)
	}
}

// The PLC program's RUN and STOP (KindState) reach the roles that follow it; a role made while the program stops is
// told before its first Apply.
func TestTheProgramsRunAndStop(t *testing.T) {
	a, b := net.Pipe()
	h := NewHost(a, "test", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.Run(ctx) }()
	rt := &runtimeSide{t: t, c: b, frames: make(chan frame, 256)}
	go func() {
		defer close(rt.frames)
		for {
			k, p, err := ReadFrame(b)
			if err != nil {
				return
			}
			rt.frames <- frame{k, p}
		}
	}()
	defer b.Close()
	rt.next(KindHello)
	newest := func() *stateful {
		statefulMu.Lock()
		defer statefulMu.Unlock()
		if len(statefuls) == 0 {
			return nil
		}
		return statefuls[len(statefuls)-1]
	}
	told := func(s *stateful, want string) {
		t.Helper()
		for end := time.Now().Add(2 * time.Second); s.history() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("told %q, want %q", s.history(), want)
			}
		}
	}
	set := func(v int, on bool) {
		d, _ := Encode(BOOL, 0, on)
		rt.send(KindValues, EncodeValues([]Raw{{V: v, Data: d}}))
	}
	before := newest()
	rt.send(KindConfig, []byte(fmt.Sprintf(objectConfig, "")))
	for end := time.Now().Add(2 * time.Second); newest() == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no role made")
		}
	}
	first := newest()
	told(first, "apply")
	rt.send(KindState, []byte{1})
	told(first, "apply run")
	rt.send(KindState, []byte{0})
	told(first, "apply run stop")
	// made again while the program stops (xEnable FALSE, then TRUE): STOP before its first Apply
	set(17, true)
	set(17, false)
	set(17, true)
	for end := time.Now().Add(2 * time.Second); newest() == first; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not made again")
		}
	}
	second := newest()
	told(second, "stop apply")
	rt.send(KindState, []byte{1})
	told(second, "stop apply run")
}
