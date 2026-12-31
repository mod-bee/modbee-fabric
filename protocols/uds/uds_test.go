// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"
	"github.com/otfabric/go-canbus/virtual"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

const bad = uint32(drv.QualityBad)

func item(address string, w pb.WireType) *pb.Item {
	return &pb.Item{Address: address, WireType: w, BitIndex: -1}
}

func TestAddresses(t *testing.T) {
	for _, c := range []struct {
		in, want string
		wire     pb.WireType
	}{
		{"did:F190", "did:F190", pb.WireType_STRING}, {" DID:0x200 @ 7e1", "did:0200@7E1", pb.WireType_UINT16}, {"did:200:3", "did:0200:3", pb.WireType_FLOAT32},
		{"did:200:1.5/2@18DA10F1", "did:0200:1.5/2@18DA10F1", pb.WireType_UINT8}, {"pid:c", "pid:0C", pb.WireType_FLOAT64}, {"pid:14/2", "pid:14/2", pb.WireType_FLOAT32},
		{"freeze:0C", "freeze:0C", pb.WireType_FLOAT64}, {"pid:0C:2", "pid:0C:2", pb.WireType_UINT8}, {"info:2", "info:02", pb.WireType_STRING},
		{"faults:Active", "faults:active", pb.WireType_STRING}, {"faults:confirmed:count@7E0/123", "faults:confirmed:count@7E0/123", pb.WireType_INT32},
		{"faults:active:p0301", "faults:active:P0301", pb.WireType_BOOL}, {"faults:active:P0301-11", "faults:active:P0301-11", pb.WireType_BOOL},
		{"faults:active:030100", "faults:active:P0301-00", pb.WireType_BOOL}, {"obd:stored:C1234", "obd:stored:C1234", pb.WireType_BOOL}, {"obd:clear", "obd:clear", pb.WireType_BOOL},
		{"routine:203", "routine:0203", pb.WireType_BOOL}, {"control:200", "control:0200", pb.WireType_UINT8}, {"control:200:release", "control:0200:release", pb.WireType_BOOL},
		{"control:200:2", "control:0200:2", pb.WireType_UINT8}, {"memory:20001000", "memory:20001000", pb.WireType_UINT32}, {"reset:Soft", "reset:soft", pb.WireType_BOOL}, {"session", "session", pb.WireType_UINT8},
	} {
		if got, err := New().Validate(item(c.in, c.wire)); err != nil || got != c.want {
			t.Errorf("%q: %q, %v", c.in, got, err)
		}
	}
	for _, c := range []struct {
		in, say string
		wire    pb.WireType
	}{
		{"did:F19X", "not an address", pb.WireType_STRING}, {"did:F190@7F8", "answers on too", pb.WireType_STRING}, {"did:F190@18DB33F1", "answers on too", pb.WireType_STRING},
		{"did:200:0", "counted from 1", pb.WireType_UINT8}, {"did:200:1.7/3", "past the byte", pb.WireType_UINT8}, {"pid:0C/2", "no value 2", pb.WireType_FLOAT64},
		{"faults:active", "is read as text", pb.WireType_UINT8}, {"faults:active:count", "is read as a number", pb.WireType_STRING}, {"faults:active:P9", "named by its code", pb.WireType_BOOL},
		{"obd:stored:P0301-11", "no kind of failure", pb.WireType_BOOL}, {"faults:clear", "true or false", pb.WireType_UINT8}, {"pid:02", "read as text", pb.WireType_UINT8},
		{"session", "a number", pb.WireType_STRING}, {"memory:20001000", "a number", pb.WireType_STRING},
	} {
		if _, err := New().Validate(item(c.in, c.wire)); err == nil || !strings.Contains(err.Error(), c.say) {
			t.Errorf("%q: %v", c.in, err)
		}
	}
}

// ecu is a control unit on the bus.
type ecu struct {
	link   *isotp.Conn
	mu     sync.Mutex
	asked  [][]byte
	dids   map[uint16][]byte
	pids   map[byte][]byte
	faults []Fault
	needs  map[uint16]byte // the session a data identifier needs
	locked map[uint16]bool

	session  byte
	open     bool
	heard    time.Time
	off      bool
	slow     time.Duration // says "not finished yet" first
	busy     int           // so often busy
	seeds    byte          // another seed each time, and none after a wrong key
	mute     bool          // says nothing to a data identifier's question, as one with only the emissions diagnostics
	routine  []byte
	memory   map[uint32][]byte
	adjusted []byte
}

func (e *ecu) answer(q []byte) []byte {
	no := func(code byte) []byte { return []byte{Refused, q[0], code} }
	yes := func(b ...byte) []byte { return append([]byte{q[0] + Answered}, b...) }
	id := func() uint16 { return binary.BigEndian.Uint16(q[1:]) }
	if e.session != 1 && time.Since(e.heard) > 5*time.Second {
		e.session, e.open = 1, false
	}
	e.heard = time.Now()
	if e.mute && q[0] == SvcRead {
		return nil
	}
	switch q[0] {
	case SvcTesterPresent:
		if q[1]&Quiet != 0 {
			return nil
		}
		return yes(0)
	case SvcSession:
		e.session, e.open = q[1], false
		return yes(q[1], 0, 50, 1, 0xF4)
	case SvcSecurity:
		switch {
		case e.session == 1:
			return no(CodeNotInSession)
		case q[1] == 3 && e.open:
			return yes(3, 0, 0, 0, 0)
		case q[1] == 3 && e.seeds > 0:
			e.seeds++
			return yes(3, e.seeds, e.seeds, e.seeds, e.seeds)
		case e.seeds > 0 && bytes.Equal(q[2:], []byte{e.seeds ^ 1, e.seeds ^ 2, e.seeds ^ 3, e.seeds ^ 4}):
			e.open = true
			return yes(4)
		case q[1] == 3:
			return yes(3, 0x11, 0x22, 0x33, 0xF4)
		case bytes.Equal(q[2:], []byte{0x11 ^ 1, 0x22 ^ 2, 0x33 ^ 3, 0xF4 ^ 4}):
			e.open = true
			return yes(4)
		}
		return no(CodeWrongKey)
	case SvcRead, SvcWrite, SvcControl:
		if id() == 0xF186 && q[0] == SvcRead {
			return yes(0xF1, 0x86, e.session)
		}
		b, ok := e.dids[id()]
		switch {
		case !ok:
			return no(CodeOutOfRange)
		case e.needs[id()] > 1 && e.session != e.needs[id()]:
			return no(CodeServiceNotNow)
		case e.locked[id()] && !e.open:
			return no(CodeDenied)
		case q[0] == SvcRead:
			return yes(append(slices.Clone(q[1:3]), b...)...)
		case q[0] == SvcControl:
			e.adjusted = slices.Clone(q[3:])
			return yes(q[1:]...)
		case len(q)-3 != len(b):
			return no(0x13)
		}
		e.dids[id()] = slices.Clone(q[3:])
		return yes(q[1:3]...)
	case SvcLive:
		if b, ok := e.pids[q[1]]; ok {
			return yes(append([]byte{q[1]}, b...)...)
		}
		return no(CodeNoSuchSub)
	case SvcFreeze:
		if b, ok := e.pids[q[1]]; ok {
			return yes(append([]byte{q[1], q[2]}, b...)...)
		}
		return no(CodeNoSuchSub)
	case SvcVehicle:
		if q[1] == 0 {
			return yes(0, 1, 0x50, 0, 0, 0)
		}
		return yes(append([]byte{q[1], 1}, "WVWZZZ1JZ3W386752"...)...)
	case SvcFaults:
		out := yes(q[1], 0xFF)
		for _, f := range e.faults {
			if f.Status&q[2] != 0 {
				out = append(out, f.Code[0], f.Code[1], f.Code[2], f.Status)
			}
		}
		return out
	case SvcStored:
		out := yes(byte(len(e.faults)))
		for _, f := range e.faults {
			out = append(out, f.Code[0], f.Code[1])
		}
		return out
	case SvcClear, SvcClearStored:
		e.faults = nil
		return yes()
	case SvcReset:
		e.session, e.open = 1, false
		return yes(q[1])
	case SvcRoutine:
		if q[1] == 3 {
			return yes(append(slices.Clone(q[1:4]), e.routine...)...)
		}
		e.routine = append([]byte{q[1]}, q[4:]...)
		return yes(q[1:4]...)
	case SvcReadMemory:
		b := e.memory[binary.BigEndian.Uint32(q[2:])]
		if b == nil {
			return no(CodeOutOfRange)
		}
		return yes(b[:binary.BigEndian.Uint16(q[6:])]...)
	case SvcWriteMemory:
		copy(e.memory[binary.BigEndian.Uint32(q[2:])], q[8:])
		return yes(q[1:8]...)
	}
	return no(CodeNoSuchService)
}

func (e *ecu) serve(ctx context.Context) {
	for {
		q, err := e.link.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, canbus.ErrClosed) {
				return
			}
			continue
		}
		e.mu.Lock()
		e.asked = append(e.asked, q)
		if e.off {
			e.mu.Unlock()
			continue
		}
		slow, busy := e.slow, e.busy > 0
		if busy {
			e.busy--
		}
		var a []byte
		if busy {
			a = []byte{Refused, q[0], CodeBusy}
		} else {
			a = e.answer(q)
		}
		e.mu.Unlock()
		if slow > 0 {
			for range 2 {
				_ = e.link.Send(ctx, []byte{Refused, q[0], CodePending})
				time.Sleep(slow)
			}
		}
		if a != nil {
			_ = e.link.Send(ctx, a)
		}
	}
}

func (e *ecu) set(f func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f()
}

func (e *ecu) questions(service byte) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, q := range e.asked {
		if q[0] == service {
			n++
		}
	}
	return n
}

// onBus runs f with a connection to an engine (7E0) beside a transmission (7E1).
func onBus(t *testing.T, settings map[string]any, f func(t *testing.T, c *conn, engine, gears *ecu)) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{})
		defer vb.Close()
		old := canlink.Transports
		defer func() { canlink.Transports = old }()
		canlink.Transports.SocketCAN = func(string, string) (canbus.Transport, error) { return vb.Open() }
		canlink.Transports.Up = func(string) error { return nil }
		p, err := vb.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := canbus.NewBus(p)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		unit := func(to canbus.ID) *ecu {
			e := &ecu{session: 1, dids: map[uint16][]byte{0xF190: []byte("WVWZZZ1JZ3W386752"), 0x0200: {0x12, 0x34}, 0x0201: {0xFF, 0xFE, 0x41, 0x48, 0, 0, 0xA5}, 0x0202: {7}},
				pids:  map[byte][]byte{0: {0x98, 0x18, 0, 0}, 0x01: {0x82, 7, 0xE5, 0}, 0x04: {0x80}, 0x05: {0x7B}, 0x0C: {0x1A, 0xF8}, 0x0D: {50}, 0x14: {0x5A, 0x80}},
				needs: map[uint16]byte{}, locked: map[uint16]bool{}, memory: map[uint32][]byte{0x20001000: {0, 0, 1, 2}}}
			if e.link, err = isotp.Dial(b, isotp.Config{TxID: to + 8, RxID: to, Padding: true}); err != nil {
				t.Fatal(err)
			}
			go e.serve(ctx)
			return e
		}
		engine, gears := unit(0x7E0), unit(0x7E1)
		defer engine.link.Close()
		defer gears.link.Close()
		// What everybody is asked, each answers.
		all, err := b.Subscribe(canbus.WithoutEcho())
		if err != nil {
			t.Fatal(err)
		}
		defer all.Close()
		go func() {
			for {
				f, err := all.Receive(ctx)
				if err != nil {
					return
				}
				if f.ID == 0x7DF {
					q := f.Payload()
					for _, e := range []*ecu{engine, gears} {
						_ = e.link.Send(ctx, e.answer(q[1:1+q[0]]))
					}
				}
			}
		}()
		config := map[string]any{"interface": "can0", "timeoutMs": 200}
		maps.Copy(config, settings)
		text, _ := json.Marshal(config)
		c, err := New().Dial(t.Context(), string(text))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		f(t, c.(*conn), engine, gears)
	})
}

func read(t *testing.T, c *conn, items ...*pb.Item) []any {
	t.Helper()
	for i, it := range items {
		it.ItemId = uint32(i + 1)
	}
	vals, err := c.Read(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]any, len(vals))
	for i, v := range vals {
		if v.Quality != drv.QualityGood {
			out[i] = v.Quality
			continue
		}
		if out[i], err = drv.FromValue(v); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func same(t *testing.T, got []any, want ...any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %#v\nwant %#v", got, want)
	}
}

func write(t *testing.T, c *conn, address string, w pb.WireType, v any) string {
	t.Helper()
	st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item(address, w), Value: drv.ToValue(0, v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	if st[0].Ok != (st[0].Error == "") {
		t.Fatalf("%v", st[0])
	}
	return st[0].Error
}

const (
	u8, u16, u32 = pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32
	i16          = pb.WireType_INT16
	f32, f64     = pb.WireType_FLOAT32, pb.WireType_FLOAT64
	text, yes    = pb.WireType_STRING, pb.WireType_BOOL
	raw          = pb.WireType_BYTES
)

func TestReading(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, engine, gears *ecu) {
		gears.dids[0x0200] = []byte{0, 5}
		same(t, read(t, c, item("did:F190", text), item("did:0200", u16), item("did:0200", u32), item("did:0200", raw), item("did:0201:1", i16), item("did:0201:3", f32),
			item("did:0201:7.6/3", u8), item("did:0201:7.1/1", yes), item("did:0200@7E1", u16), item("did:0999", u16)),
			"WVWZZZ1JZ3W386752", uint64(0x1234), uint64(0x1234), []byte{0x12, 0x34}, int64(-2), 12.5, uint64(5), true, uint64(5), bad)
		if n := engine.questions(SvcRead); n != 4 {
			t.Errorf("one record is asked for once for all its points: %d questions", n)
		}
		same(t, read(t, c, item("pid:0C", f64), item("pid:05", i16), item("pid:0D", u8), item("pid:04", f64), item("pid:01", yes), item("pid:01/2", u8), item("pid:14/2", f64), item("freeze:0C", f64),
			item("pid:0C", raw), item("pid:0C:1", raw), item("pid:5C", f64), item("info:02", text)),
			1726.0, int64(83), uint64(50), 50.196078, true, uint64(2), 0.0, 1726.0, bad, []byte{0x1A, 0xF8}, bad, "WVWZZZ1JZ3W386752")
	})
}

func TestFaults(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, engine, _ *ecu) {
		engine.faults = []Fault{{Code: [3]byte{0x03, 0x01, 0x11}, Status: StatusActive | StatusConfirmed}, {Code: [3]byte{0xC1, 0x23, 0}, Status: StatusConfirmed}}
		same(t, read(t, c, item("faults:active", text), item("faults:confirmed", text), item("faults:confirmed:count", u8), item("faults:active:P0301", yes), item("faults:active:P0301-12", yes),
			item("faults:confirmed:U0123", yes), item("faults:active:U0123", yes), item("faults:pending", text), item("obd:stored", text), item("obd:stored:count", u16), item("obd:permanent", text)),
			"P0301-11", "P0301-11, U0123", uint64(2), true, false, true, false, "", "P0301, U0123", uint64(2), bad)
		if why := write(t, c, "faults:clear", yes, false); why != "" || len(engine.faults) != 2 {
			t.Errorf("false clears nothing: %s", why)
		}
		if why := write(t, c, "faults:clear", yes, true); why != "" {
			t.Error(why)
		}
		same(t, read(t, c, item("faults:confirmed:count", u8)), uint64(0))
	})
}

func TestWriting(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		for _, w := range []struct {
			address string
			wire    pb.WireType
			v       any
			id      uint16
			want    []byte
		}{
			{"did:0200", u32, uint64(0xABCD), 0x0200, []byte{0xAB, 0xCD}}, // as long as the record is
			{"did:0200:2", u8, uint64(1), 0x0200, []byte{0xAB, 1}},
			{"did:0201:3", f32, 1.5, 0x0201, []byte{0xFF, 0xFE, 0x3F, 0xC0, 0, 0, 0xA5}},
			{"did:0201:7.6/3", u8, uint64(2), 0x0201, []byte{0xFF, 0xFE, 0x3F, 0xC0, 0, 0, 0x45}},
			{"did:0202", raw, []byte{9}, 0x0202, []byte{9}},
			{"did:F190", text, "ABC", 0xF190, []byte("ABC              ")},
		} {
			if why := write(t, c, w.address, w.wire, w.v); why != "" || !bytes.Equal(e.dids[w.id], w.want) {
				t.Errorf("%s: %s, % X", w.address, why, e.dids[w.id])
			}
		}
		for address, say := range map[string]string{"did:0200": "does not fit in the record's 2 bytes", "did:0999": "does not have this", "pid:0C": "is read, not written"} {
			if why := write(t, c, address, u32, uint64(70000)); !strings.Contains(why, say) {
				t.Errorf("%s: %q", address, why)
			}
		}
		if why := write(t, c, "control:0202", u8, uint64(80)); why != "" || !bytes.Equal(e.adjusted, []byte{3, 80}) {
			t.Errorf("an output by hand: %s, % X", why, e.adjusted)
		}
		if why := write(t, c, "control:0202:release", yes, true); why != "" || !bytes.Equal(e.adjusted, []byte{0}) {
			t.Errorf("an output given back: %s, % X", why, e.adjusted)
		}
		if why := write(t, c, "routine:0203", yes, true); why != "" || !bytes.Equal(e.routine, []byte{1}) {
			t.Errorf("a routine started: %s, % X", why, e.routine)
		}
		if why := write(t, c, "routine:0203", u16, uint64(0x0102)); why != "" {
			t.Error(why)
		}
		same(t, read(t, c, item("routine:0203", raw), item("routine:0203:2", u16)), []byte{1, 1, 2}, uint64(0x0102))
		if why := write(t, c, "memory:20001000", u16, uint64(0x0A0B)); why != "" {
			t.Error(why)
		}
		same(t, read(t, c, item("memory:20001000", u32), item("memory:20009999", u32), item("faults:clear", yes)), uint64(0x0A0B0102), bad, false)
	})
}

func TestASessionIsKept(t *testing.T) {
	onBus(t, map[string]any{"session": 3, "securityLevel": 3, "securityMethod": "xor", "securityKey": "01 02 03 04"}, func(t *testing.T, c *conn, e, gears *ecu) {
		e.needs[0x0200], e.locked[0x0202] = 3, true
		want := func(why string) {
			t.Helper()
			t.Log(why)
			same(t, read(t, c, item("did:0200", u16), item("did:0202", u8), item("session", u8)), uint64(0x1234), uint64(7), uint64(3))
		}
		want("at first")
		time.Sleep(time.Minute)
		if n := e.questions(SvcSession); n != 1 {
			t.Errorf("it is kept: opened %d times", n)
		}
		want("after a minute without a question")
		if why := write(t, c, "reset:hard", yes, true); why != "" {
			t.Error(why)
		}
		want("after it was started again by the gateway")
		e.set(func() { e.session, e.open = 1, false })
		want("after it was started again by itself")
		e.set(func() { e.open = false })
		want("after it was locked again")
		same(t, read(t, c, item("did:0200@7E1", u16)), uint64(0x1234))
		if gears.session != 3 {
			t.Error("the others are brought into the session too")
		}
	})
}

func TestSlowAndBusy(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		e.set(func() { e.slow, e.busy = 3*time.Second, 2 })
		began := time.Now()
		same(t, read(t, c, item("did:0200", u16)), uint64(0x1234))
		if d := time.Since(began); d < 18*time.Second || d > 20*time.Second {
			t.Errorf("%s: it is waited for, and asked again while it is busy", d)
		}
	})
}

func TestSilence(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, gears *ecu) {
		gears.set(func() { gears.off = true })
		began := time.Now()
		same(t, read(t, c, item("did:0200@7E1", u16), item("did:0201@7E1", raw), item("did:0200", u16)), bad, bad, uint64(0x1234))
		same(t, read(t, c, item("did:0200@7E1", u16), item("did:0200", u16)), bad, uint64(0x1234))
		if d := time.Since(began); d > 300*time.Millisecond {
			t.Errorf("one that is off holds the others up for %s", d)
		}
		gears.set(func() { gears.off = false })
		time.Sleep(silentFor)
		same(t, read(t, c, item("did:0200@7E1", u16)), uint64(0x1234))
		e.set(func() { e.off = true })
		if _, err := c.Read(t.Context(), []*pb.Item{item("did:0200", u16)}); !errors.Is(err, ErrSilent) || !strings.Contains(err.Error(), "7E0, on the CAN interface can0") {
			t.Errorf("the connection's own ends it: %v", err)
		}
	})
}

func TestTwoAskAtOnce(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		other, err := New().Dial(t.Context(), `{"interface":"can0"}`)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		var wg sync.WaitGroup
		for _, x := range []*conn{c, other.(*conn)} {
			wg.Go(func() {
				for range 50 {
					same(t, read(t, x, item("did:F190", text), item("did:0200", u16), item("did:0201", raw)), "WVWZZZ1JZ3W386752", uint64(0x1234), []byte{0xFF, 0xFE, 0x41, 0x48, 0, 0, 0xA5})
				}
			})
		}
		wg.Wait()
	})
	if len(turns.of) != 0 {
		t.Errorf("%d are kept", len(turns.of))
	}
}

func TestIdentity(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		if id, err := c.Identity(t.Context()); err != nil || id != "control unit Engine 7E0, WVWZZZ1JZ3W386752 on the CAN interface can0" {
			t.Errorf("%q, %v", id, err)
		}
		e.set(func() { e.mute = true })
		if id, err := c.Identity(t.Context()); err != nil || id != "control unit Engine 7E0, WVWZZZ1JZ3W386752 on the CAN interface can0" {
			t.Errorf("one with only the emissions diagnostics: %q, %v", id, err)
		}
		if n := browsed(t, c, "about@7E0"); !slices.ContainsFunc(n, func(s string) bool { return strings.HasPrefix(s, "info:02") }) {
			t.Errorf("about one with only the emissions diagnostics: %v", n)
		}
	})
}

func browsed(t *testing.T, c *conn, from string) (out []string) {
	t.Helper()
	if err := c.Browse(t.Context(), &pb.BrowseRequest{From: from, Depth: 1}, func(n *pb.BrowseNode) error {
		out = append(out, n.Address)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each wrong key counts, and enough of them lock the control unit: one that was wrong is not tried again at once.
func TestAWrongKeyIsNotTriedAgain(t *testing.T) {
	clear(shut.of)
	settings := map[string]any{"session": 3, "securityLevel": 3, "securityMethod": "xor", "securityKey": "01 02 03 04"}
	onBus(t, settings, func(t *testing.T, c *conn, e, _ *ecu) {
		e.set(func() { e.session = 1 })
		dial := func(key string) error {
			settings := maps.Clone(settings)
			settings["interface"], settings["timeoutMs"], settings["securityKey"] = "can0", 200, key
			b, _ := json.Marshal(settings)
			c, err := New().Dial(t.Context(), string(b))
			if err == nil {
				_ = c.Close()
			}
			return err
		}
		before := e.questions(SvcSecurity)
		for i, say := range []string{"the key is wrong", "is not tried again before", "is not tried again before"} {
			if err := dial("09 09 09 09"); err == nil || !strings.Contains(err.Error(), say) {
				t.Errorf("try %d: %v", i+1, err)
			}
		}
		if n := e.questions(SvcSecurity) - before; n != 2 { // for the seed, and with the key
			t.Errorf("asked %d times", n)
		}
		if err := dial("01 02 03 04"); err != nil {
			t.Errorf("another key is tried at once: %v", err)
		}
		time.Sleep(wrongKey)
		if err := dial("09 09 09 09"); err == nil || strings.Contains(err.Error(), "not tried again") {
			t.Errorf("after a while: %v", err)
		}
	})
}

// Two that find the control unit locked open it once: a second seed would make the first one's key wrong.
func TestTwoThatFindItLockedOpenItOnce(t *testing.T) {
	settings := map[string]any{"session": 3, "securityLevel": 3, "securityMethod": "xor", "securityKey": "01 02 03 04"}
	onBus(t, settings, func(t *testing.T, c *conn, e, _ *ecu) {
		e.set(func() { e.seeds, e.locked[0x0202] = 1, true })
		for round := range 5 {
			e.set(func() { e.session, e.open = 1, false })
			before := e.questions(SvcSecurity)
			var wg sync.WaitGroup
			for range 6 {
				wg.Go(func() { same(t, read(t, c, item("did:0202", u8)), uint64(7)) })
			}
			wg.Wait()
			if n := e.questions(SvcSecurity) - before; n != 2 {
				t.Errorf("round %d: %d questions to unlock it", round, n)
			}
		}
		// A connection beside it, too.
		e.set(func() { e.session, e.open = 1, false })
		settings["interface"], settings["timeoutMs"] = "can0", 200
		b, _ := json.Marshal(settings)
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = c.Read(t.Context(), []*pb.Item{item("did:0202", u8)}) })
		wg.Go(func() {
			other, err := New().Dial(t.Context(), string(b))
			if err != nil {
				t.Error(err)
				return
			}
			_ = other.Close()
		})
		wg.Wait()
		same(t, read(t, c, item("did:0202", u8)), uint64(7))
	})
}

func TestARecordThatCannotBeReadIsNotWrittenInPart(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		e.locked[0x0202] = true
		for _, address := range []string{"did:0202", "did:0202:1", "did:0202:1.3/2"} {
			w, v := yes, any(true)
			if address != "did:0202" {
				w, v = u8, uint64(1)
			}
			if why := write(t, c, address, w, v); !strings.Contains(why, "the rest of the record would be lost") {
				t.Errorf("%s: %q", address, why)
			}
		}
		if n := e.questions(SvcWrite); n != 0 {
			t.Errorf("%d were written", n)
		}
	})
}

func TestTwoBitsOfOneByteAreWrittenAtOnce(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		e.dids[0x0202] = []byte{0}
		var wg sync.WaitGroup
		for bit := range 8 {
			wg.Go(func() {
				st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: &pb.Item{Address: "did:0202:1", WireType: yes, BitIndex: int32(bit)}, Value: drv.ToValue(0, true, 0)}})
				if err != nil || !st[0].Ok {
					t.Errorf("bit %d: %v, %v", bit, st, err)
				}
			})
		}
		wg.Wait()
		if e.dids[0x0202][0] != 0xFF {
			t.Errorf("% X", e.dids[0x0202])
		}
	})
}

func TestBrowsing(t *testing.T) {
	onBus(t, nil, func(t *testing.T, c *conn, e, _ *ecu) {
		browse := func(from string) map[string]*pb.BrowseNode {
			got := map[string]*pb.BrowseNode{}
			if err := c.Browse(t.Context(), &pb.BrowseRequest{From: from, Depth: 1}, func(n *pb.BrowseNode) error {
				if got[n.Address] != nil {
					t.Errorf("%s is listed twice", n.Address)
				}
				got[n.Address] = n
				if n.Readable {
					if a, err := New().Validate(item(n.Address, n.WireType)); err != nil || a != n.Address {
						t.Errorf("%s as it is offered: %q, %v", n.Address, a, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", from, err)
			}
			return got
		}
		names := func(from string, want map[string]string) {
			t.Helper()
			got := map[string]string{}
			for a, n := range browse(from) {
				got[a] = n.Name
			}
			for a, n := range want {
				if got[a] != n {
					t.Errorf("%s: %s is %q, want %q (%v)", from, a, got[a], n, got)
				}
			}
		}
		names("", map[string]string{"unit@7E0": "Engine (7E0)", "unit@7E1": "Transmission (7E1)"})
		names("unit@7E0", map[string]string{"live@7E0": "Live data", "about@7E0": "About it", "faults@7E0": "Faults", "data@7E0": "Data identifiers"})
		names("live@7E0", map[string]string{"pid:01": "Malfunction lamp", "pid:01/2": "Number of stored faults", "pid:04": "Engine load", "pid:05": "Coolant temperature", "pid:0C": "Engine speed", "pid:0D": "Vehicle speed"})
		names("live@7E1", map[string]string{"pid:0C@7E1": "Engine speed"})
		names("about@7E0", map[string]string{"did:F190": "Vehicle identification number", "info:02": "Vehicle identification number (OBD-II)"})
		names("faults@7E0", map[string]string{"faults:active": "Active faults", "faults:clear": "Clear the faults", "obd:stored:count": "Number of stored emissions faults"})
		if n := browse("data@7E0"); len(n) != 256 || n["data:02@7E0"].Name != "0200 to 02FF" {
			t.Errorf("%d blocks", len(n))
		}
		if n := browse("data:02@7E0"); len(n) != 3 || n["did:0200"].WireType != u16 || n["did:0200"].Description != "2 bytes, now 12 34" {
			t.Errorf("%v", n)
		}
	})
}

func TestSettings(t *testing.T) {
	for settings, say := range map[string]string{
		`{}`: "CAN interface is not set", `{"interface":"can0","unit":"7F9"}`: "answers on too", `{"interface":"can0","session":200}`: "1 to 126",
		`{"interface":"can0","securityLevel":2}`: "odd number", `{"interface":"can0","securityLevel":1}`: "hexadecimal digits", `{"interface":"can0","frames":"xl"}`: "classic or fd",
	} {
		if _, err := New().Dial(t.Context(), settings); err == nil || !strings.Contains(err.Error(), say) {
			t.Errorf("%s: %v", settings, err)
		}
	}
	for method, want := range map[string][]byte{"fixed": {0xFF, 2}, "xor": {1, 1, 0xFD, 1}, "add": {1, 2, 1, 5}} {
		if got := (&Config{SecurityMethod: method, secret: []byte{0xFF, 2}}).key([]byte{1, 1, 2, 3}); !bytes.Equal(got, want) {
			t.Errorf("%s: % X, want % X", method, got, want)
		}
	}
}

func TestLiveDataBothWays(t *testing.T) {
	for i := range lives {
		v := &lives[i]
		data := make([]byte, 8)
		for j := range data {
			data[j] = 0x5A
		}
		if v.has != 0 {
			data[0] = 0xFF
		}
		if v.texts != nil {
			data[v.at] = 4
		}
		x, err := v.take(v.wire(), data)
		if err != nil {
			t.Errorf("%s: %v", v.name, err)
			continue
		}
		back, err := v.lay(data, x)
		if err != nil || !bytes.Equal(back, data) {
			t.Errorf("%s: %v, % X, %v", v.name, x, back, err)
		}
	}
}

func TestValuesAreTheAddressesTheyName(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range Values() {
		p, err := parse("pid:" + v.Number)
		if err != nil || p.live == nil || p.live.name != v.Name || seen[v.Number] || p.live.wire() != v.Wire {
			t.Errorf("%+v: %v", v, err)
		}
		seen[v.Number] = true
	}
	if v := Values()[0]; v.Name != "Engine speed" || v.Unit != "rpm" {
		t.Errorf("the first one is %+v", v)
	}
}
