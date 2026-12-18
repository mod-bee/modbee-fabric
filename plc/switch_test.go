package plc

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// switching is a role that records the host's Switch calls for its devices.
type switching struct {
	stateful
	smu      sync.Mutex
	switched []string
}

func (s *switching) Switch(device string, on bool) {
	s.smu.Lock()
	s.switched = append(s.switched, fmt.Sprintf("%s %v", device, on))
	s.smu.Unlock()
}

func (s *switching) calls() string {
	s.smu.Lock()
	defer s.smu.Unlock()
	return strings.Join(s.switched, ", ")
}

var (
	switchingMu sync.Mutex
	switchings  []*switching
)

func init() {
	Register("test-switching", func(env Env) Role {
		s := &switching{stateful: stateful{env: env}}
		switchingMu.Lock()
		switchings = append(switchings, s)
		switchingMu.Unlock()
		return s
	})
}

const switchConfig = `{"nodes":[
 {"id":"p","name":"Proto","type":"test-switching","kind":"protocol","iface":"eth0","task":0,"settings":{},"lists":{}},
 {"id":"dev","name":"Pump","type":"generic","kind":"device","parent":"p","iface":"eth0","task":0,"settings":{},"lists":{},
  "object":{
   "eState":{"v":32,"name":"PLC1.Net.Proto.Pump.eState","type":"INT","addr":102},
   "xEnable":{"v":30,"name":"PLC1.Net.Proto.Pump.xEnable","type":"BOOL","addr":100},
   "xConfirmError":{"v":31,"name":"PLC1.Net.Proto.Pump.xConfirmError","type":"BOOL","addr":101}}}
]}`

// A device's object inputs reach its role (Switcher): xEnable switches it off and on; a rising edge of xConfirmError
// while it has an error switches it off and on again.
func TestADevicesObjectInputsReachItsRole(t *testing.T) {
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
	go func() { // the host's writes are not looked at here
		for range rt.frames {
		}
	}()
	set := func(v int, on bool) {
		d, _ := Encode(BOOL, 0, on)
		rt.send(KindValues, EncodeValues([]Raw{{V: v, Data: d}}))
	}
	switchingMu.Lock()
	before := len(switchings)
	switchingMu.Unlock()
	rt.send(KindConfig, []byte(switchConfig))
	var s *switching
	for end := time.Now().Add(3 * time.Second); s == nil; time.Sleep(5 * time.Millisecond) {
		switchingMu.Lock()
		if len(switchings) > before {
			s = switchings[before]
		}
		switchingMu.Unlock()
		if time.Now().After(end) {
			t.Fatal("no role")
		}
	}
	want := func(calls string) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); s.calls() != calls; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("switched: %q, want %q", s.calls(), calls)
			}
		}
	}
	set(31, false)
	set(30, false)
	want("dev false")
	set(30, true)
	want("dev false, dev true")
	ReportState(s.env, "dev", NodeState{State: StateError, Error: "no answer"})
	set(31, true)
	want("dev false, dev true, dev false, dev true")
}
