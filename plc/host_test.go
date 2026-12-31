// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// plusOne writes in+1 to out whenever in changes; it records what it was given.
type plusOne struct {
	env     Env
	mu      sync.Mutex
	in, out int
	applied int
	echoes  int
	resets  int
	closed  bool
}

func (p *plusOne) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resets++
}

func (p *plusOne) Apply(_ context.Context, n *Node) error {
	var s struct {
		In  *Var `json:"in"`
		Out *Var `json:"out"`
	}
	if err := n.SettingsInto(&s); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applied++
	if s.In == nil || s.Out == nil {
		return nil
	}
	p.in, p.out = s.In.V, s.Out.V
	return nil
}

func (p *plusOne) Changed(vals []Value) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range vals {
		if v.Echo {
			p.echoes++
		}
		if v.Var == p.in {
			_ = p.env.Write(p.out, v.Value.(int64)+1)
		}
	}
}

func (p *plusOne) Status() any { return map[string]any{"ok": true} }
func (p *plusOne) Close()      { p.mu.Lock(); p.closed = true; p.mu.Unlock() }
func (p *plusOne) Act(_ context.Context, action string) (string, error) {
	if action == "file" {
		return "made", p.env.File("t.txt", []byte("hello"))
	}
	return "", os.ErrInvalid
}

var (
	madeMu sync.Mutex
	made   []*plusOne
)

func init() {
	Register("test-plus-one", func(env Env) Role {
		p := &plusOne{env: env}
		madeMu.Lock()
		made = append(made, p)
		madeMu.Unlock()
		return p
	})
}

type runtimeSide struct {
	t      *testing.T
	c      net.Conn
	frames chan frame
}

type frame struct {
	kind byte
	p    []byte
}

func (r *runtimeSide) send(kind byte, p []byte) {
	r.t.Helper()
	if _, err := r.c.Write(AppendFrame(nil, kind, p)); err != nil {
		r.t.Fatal(err)
	}
}

// next is the next frame of the kind, skipping others (status, log).
func (r *runtimeSide) next(kind byte) []byte {
	r.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				r.t.Fatalf("the program closed before a frame of kind %d", kind)
			}
			if f.kind == kind {
				return f.p
			}
		case <-deadline:
			r.t.Fatalf("no frame of kind %d", kind)
		}
	}
}

// writesWithin counts the Writes frames that come within d.
func (r *runtimeSide) writesWithin(d time.Duration) int {
	n := 0
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				return n
			}
			if f.kind == KindWrites {
				n++
			}
		case <-deadline:
			return n
		}
	}
}

const testConfig = `{"nodes":[
 {"id":"n1","name":"Plus","type":"test-plus-one","kind":"protocol","iface":"eth0","task":0,
  "settings":{"in":{"v":0,"name":"Main.a","type":"DINT","addr":0},"out":{"v":1,"name":"Main.b","type":"DINT","addr":4}},
  "lists":{}},
 {"id":"n2","name":"Nothing","type":"no-such-protocol","kind":"protocol","iface":"eth0","task":0,"settings":{},"lists":{}}
]}`

func TestHost(t *testing.T) {
	madeMu.Lock()
	made = nil
	madeMu.Unlock()
	a, b := net.Pipe()
	dir := t.TempDir()
	h := NewHost(a, "test", dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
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

	var hello struct {
		Version   string   `json:"version"`
		Protocols []string `json:"protocols"`
	}
	if err := json.Unmarshal(rt.next(KindHello), &hello); err != nil || hello.Version != "test" {
		t.Fatalf("hello %+v %v", hello, err)
	}
	if !strings.Contains(strings.Join(hello.Protocols, ","), "test-plus-one") {
		t.Fatalf("hello names %v", hello.Protocols)
	}

	rt.send(KindConfig, []byte(testConfig))
	var st struct {
		Nodes []struct {
			ID, Error string
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rt.next(KindStatus), &st); err != nil || len(st.Nodes) != 2 {
		t.Fatalf("status %s %v", st, err)
	}
	if st.Nodes[0].ID != "n1" || st.Nodes[0].Error != "" || !strings.Contains(st.Nodes[1].Error, "no-such-protocol") {
		t.Fatalf("status %+v", st)
	}

	// the program's a = 41: the role writes b = 42
	v41, _ := Encode(DINT, 0, 41)
	rt.send(KindValues, EncodeValues([]Raw{{V: 0, Data: v41}}))
	ws, err := DecodeValues(rt.next(KindWrites))
	if err != nil || len(ws) != 1 || ws[0].V != 1 {
		t.Fatalf("writes %v %v", ws, err)
	}
	if got, _ := Decode(DINT, ws[0].Data); got != int64(42) {
		t.Fatalf("wrote %v", got)
	}

	// b = 42 comes back in the program's copy: an echo
	rt.send(KindValues, EncodeValues([]Raw{{V: 1, Data: ws[0].Data}}))
	waitFor(t, func() bool { p := made[0]; p.mu.Lock(); defer p.mu.Unlock(); return p.echoes == 1 })

	// the runtime's whole copy again (the same bytes): no change for the role
	rt.send(KindValues, EncodeValues([]Raw{{V: 0, Data: v41}, {V: 1, Data: ws[0].Data}}))
	time.Sleep(50 * time.Millisecond)
	if n := func() int { p := made[0]; p.mu.Lock(); defer p.mu.Unlock(); return p.echoes }(); n != 1 {
		t.Fatalf("a copy sent again was taken for changes (%d echoes)", n)
	}
	if extra := rt.writesWithin(100 * time.Millisecond); extra != 0 {
		t.Fatalf("a copy sent again was written on (%d writes)", extra)
	}

	// a cold start: the role is told, and what this program wrote is forgotten (42 again is no echo now)
	rt.send(KindReset, []byte{1}) // another task's: not this node's
	rt.send(KindReset, []byte{0})
	waitFor(t, func() bool { p := made[0]; p.mu.Lock(); defer p.mu.Unlock(); return p.resets == 1 })
	rt.send(KindValues, EncodeValues([]Raw{{V: 1, Data: ws[0].Data}}))
	time.Sleep(50 * time.Millisecond)
	if p := made[0]; func() int { p.mu.Lock(); defer p.mu.Unlock(); return p.echoes }() != 1 {
		t.Fatal("after a cold start, the value written before counted as an echo")
	}

	// an action makes a file the runtime reads
	rt.send(KindAction, []byte(`{"id":7,"action":"n1/file"}`))
	var ad struct {
		ID  int    `json:"id"`
		OK  bool   `json:"ok"`
		Why string `json:"why"`
	}
	if err := json.Unmarshal(rt.next(KindActionDone), &ad); err != nil || ad.ID != 7 || !ad.OK || ad.Why != "made" {
		t.Fatalf("action %+v %v", ad, err)
	}
	if f, err := os.ReadFile(filepath.Join(dir, "files", "t.txt")); err != nil || string(f) != "hello" {
		t.Fatalf("file %q %v", f, err)
	}
	rt.send(KindAction, []byte(`{"id":8,"action":"n9/file"}`))
	if err := json.Unmarshal(rt.next(KindActionDone), &ad); err != nil || ad.ID != 8 || ad.OK {
		t.Fatalf("action on no node %+v %v", ad, err)
	}

	// the same configuration again: the role keeps running untouched
	rt.send(KindValues, EncodeValues([]Raw{{V: 0, Data: v41}}))
	rt.next(KindWrites)
	rt.send(KindConfig, []byte(testConfig))
	rt.next(KindStatus)
	if len(made) != 1 || made[0].applied != 1 {
		t.Fatalf("made %d roles, applied %d", len(made), made[0].applied)
	}
	// the same configuration again, and the runtime's whole copy after it: nothing changed, nothing is written
	rt.send(KindValues, EncodeValues([]Raw{{V: 0, Data: v41}}))
	if n := rt.writesWithin(100 * time.Millisecond); n != 0 {
		t.Fatalf("the copy after the same configuration was taken for a change (%d writes)", n)
	}
	// renumbered: applied again, same role
	rt.send(KindConfig, []byte(strings.ReplaceAll(strings.ReplaceAll(testConfig, `"v":0`, `"v":5`), `"v":1`, `"v":0`)))
	rt.next(KindStatus)
	if len(made) != 1 || made[0].applied != 2 || made[0].in != 5 || made[0].out != 0 {
		t.Fatalf("renumbered: made %d applied %d in %d out %d", len(made), made[0].applied, made[0].in, made[0].out)
	}
	// the same server under another id (a project made again): the role goes on, given the new node
	moved := strings.ReplaceAll(testConfig, `"id":"n1"`, `"id":"n7"`)
	rt.send(KindConfig, []byte(moved))
	rt.next(KindStatus)
	if len(made) != 1 || made[0].closed || made[0].applied != 3 {
		t.Fatalf("moved: made %d closed %v applied %d", len(made), made[0].closed, made[0].applied)
	}
	rt.send(KindAction, []byte(`{"id":9,"action":"n7/file"}`))
	if err := json.Unmarshal(rt.next(KindActionDone), &ad); err != nil || !ad.OK {
		t.Fatalf("action on the moved node %+v %v", ad, err)
	}
	// the node removed: the role closed
	rt.send(KindConfig, []byte(`{"nodes":[]}`))
	rt.next(KindStatus)
	waitFor(t, func() bool { p := made[0]; p.mu.Lock(); defer p.mu.Unlock(); return p.closed })

	// the runtime closes its end: Run ends
	b.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end when the runtime closed")
	}
	cancel()
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// Values written together go to the runtime together: one Writes frame, never split over two (a trap's count and its
// variable bindings reach the program before the same run of their task).
func TestWriteAllIsOneFrame(t *testing.T) {
	h := NewHost(nil, "test", "")
	h.vars[1] = Var{V: 1, Name: "Count", Type: UDINT}
	h.vars[2] = Var{V: 2, Name: "Index", Type: DINT}
	h.vars[3] = Var{V: 3, Name: "Text", Type: STR, Length: 8}
	if err := h.writeAll([]Value{{Var: 1, Value: uint64(2)}, {Var: 9, Value: int64(1)}, {Var: 2, Value: int64(5)}, {Var: 3, Value: "hot"}}); err == nil {
		t.Fatal("a variable the configuration does not have is refused")
	}
	select {
	case <-h.kick:
	default:
		t.Fatal("the writer was not told")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) != 3 || h.pending[0].V != 1 || h.pending[1].V != 2 || h.pending[2].V != 3 {
		t.Fatalf("pending %v", h.pending)
	}
}

// late starts at the third try (an interface that came up later); then it runs, and is not applied again.
type late struct{ tries int32 }

func (l *late) Apply(context.Context, *Node) error {
	if n := atomic.AddInt32(&l.tries, 1); n < 3 {
		return errors.New("no such interface")
	}
	return nil
}
func (l *late) Changed([]Value) {}
func (l *late) Status() any     { return nil }
func (l *late) Close()          {}

// lateRole is the one the running test looks at: a protocol is registered once, a test may run several times.
var lateRole atomic.Pointer[late]

func init() { Register("test-late", func(Env) Role { return lateRole.Load() }) }

func TestStartsAgain(t *testing.T) {
	first, most := retryFirst, retryMost
	retryFirst, retryMost = 10*time.Millisecond, 20*time.Millisecond
	defer func() { retryFirst, retryMost = first, most }()
	l := &late{}
	lateRole.Store(l)
	a, b := net.Pipe()
	defer b.Close()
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
	rt.send(KindConfig, []byte(`{"nodes":[{"id":"n1","name":"Late","type":"test-late","kind":"protocol","iface":"eth0","task":0,"settings":{},"lists":{}}]}`))
	var logs []string
	var errs []string
	for end := time.After(4500 * time.Millisecond); ; {
		select {
		case f := <-rt.frames:
			switch f.kind {
			case KindLog:
				logs = append(logs, string(f.p))
			case KindStatus:
				var s struct {
					Nodes []struct {
						Error string `json:"error"`
					} `json:"nodes"`
				}
				if json.Unmarshal(f.p, &s) == nil && len(s.Nodes) == 1 {
					errs = append(errs, s.Nodes[0].Error)
				}
			}
			continue
		case <-end:
		}
		break
	}
	if n := atomic.LoadInt32(&l.tries); n != 3 {
		t.Fatalf("applied %d times", n)
	}
	if len(errs) < 4 || errs[0] != "no such interface" || errs[len(errs)-1] != "" {
		t.Fatalf("status %q", errs)
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "no such interface") || !strings.Contains(logs[1], "runs now") {
		t.Fatalf("log %q (an error that stays is logged once)", logs)
	}
}
