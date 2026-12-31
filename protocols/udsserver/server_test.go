// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package udsserver

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"
	"github.com/otfabric/go-canbus/virtual"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type core struct {
	mu     sync.Mutex
	writes []string
	refuse string
	slow   time.Duration
}

func (c *core) WriteTag(_ context.Context, tag string, v any, client string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	time.Sleep(c.slow)
	b, _ := json.Marshal(v)
	c.writes = append(c.writes, tag+"="+string(b)+" from "+client)
	if tag == c.refuse {
		return errors.New("Out of the tag's write range.")
	}
	return nil
}

func (c *core) took() []string {
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() { c.writes = nil }()
	return c.writes
}

func config(points ...Point) Config {
	for i := range points {
		points[i].Path = "Tags/" + points[i].TagID
	}
	return Config{Version: 1, Link: canlink.Link{Interface: "can0"}, Unit: "7E3", Points: points}
}

// asker is a tester on the bus.
type asker struct {
	t   *testing.T
	bus *canbus.Bus
	tp  *isotp.Conn
}

// ask sends a question, and returns all that comes back, up to the answer.
func (a *asker) ask(q string) string {
	a.t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(q, " ", ""))
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.tp.Send(a.t.Context(), b); err != nil {
		a.t.Fatal(err)
	}
	var out []string
	for {
		ctx, cancel := context.WithTimeout(a.t.Context(), 6*time.Second)
		r, err := a.tp.Receive(ctx)
		cancel()
		if err != nil {
			return strings.Join(append(out, "-"), " ")
		}
		out = append(out, strings.ToUpper(hex.EncodeToString(r)))
		if len(r) != 3 || r[0] != 0x7F || r[2] != 0x78 {
			return strings.Join(out, " ")
		}
	}
}

func (a *asker) want(q, want string) {
	a.t.Helper()
	if got := a.ask(q); got != strings.ReplaceAll(want, " ", "") {
		a.t.Errorf("%s: %s, not %s", q, got, want)
	}
}

func bus(t *testing.T, cfg Config, f func(t *testing.T, s *Server, c *core, a *asker)) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{})
		defer vb.Close()
		c := &core{}
		s := New(c, "", t.Logf)
		s.open = func(context.Context, canlink.Link, string) (canbus.Transport, error) { return vb.Open() }
		s.up = func(canlink.Link) error { return nil }
		s.manage = func(canlink.Link, string, can.Managed) error { return nil }
		if err := s.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		p, err := vb.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := canbus.NewBus(p)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		tp, err := isotp.Dial(b, isotp.Config{TxID: 0x7E3, RxID: 0x7EB, Padding: true, MaxMessageSize: 4095})
		if err != nil {
			t.Fatal(err)
		}
		defer tp.Close()
		f(t, s, c, &asker{t, b, tp})
	})
}

func q(id string, v any) northbound.Value { return northbound.Value{ID: id, V: v, Q: 192} }

var points = []Point{
	{TagID: "level", DataType: "float", Address: "did:0200", WireType: "UINT16", Bit: -1},
	{TagID: "temp", DataType: "int", Address: "did:0200:3", WireType: "INT16", Bit: -1, Writable: true},
	{TagID: "on", DataType: "bool", Address: "did:0200:5", WireType: "BOOL", Bit: 2, Writable: true},
	{TagID: "name", DataType: "string", Address: "did:F190", WireType: "STRING", Bit: -1},
	{TagID: "set", DataType: "int", Address: "did:0300", WireType: "UINT8", Bit: -1, Writable: true},
	{TagID: "rpm", DataType: "float", Address: "pid:0C"},
	{TagID: "hot", DataType: "bool", Address: "fault:P0217"},
	{TagID: "dry", DataType: "bool", Address: "fault:P0301-11"},
}

func TestATesterReadsAndWrites(t *testing.T) {
	bus(t, config(points...), func(t *testing.T, s *Server, c *core, a *asker) {
		a.want("220200", "7F2222")
		s.SetValues([]northbound.Value{q("level", 1000.0), q("temp", -2.0), q("on", 1.0), q("name", "MODBEE-01"), q("set", 5.0), q("rpm", 1726.0), q("hot", 0.0), q("dry", 0.0)})
		a.want("3E00", "7E00")
		a.want("220200", "62 0200 03E8 FFFE 04")
		a.want("22F190", "62 F190"+hex.EncodeToString([]byte{})+"4D4F444245452D3031")
		a.want("22 0300 F190 9999", "62 0300 05 F190 4D4F444245452D3031")
		a.want("229999", "7F2231")
		a.want("22F186", "62F18601")
		a.want("2202", "7F2213")
		a.want("AA00", "7FAA11")

		a.want("2E 0300 07", "6E0300")
		a.want("2E 0200 03E8 0014 00", "6E0200")
		if got := c.took(); !slices.Equal(got, []string{`set=7 from tester on 7E3`, `temp=20 from tester on 7E3`, `on=false from tester on 7E3`}) {
			t.Errorf("written: %v", got)
		}
		a.want("2E 0200 03E9 0014 00", "7F2E31") // the level is not for writing
		a.want("2E 0300 0700", "7F2E13")
		a.want("2E F190 41", "7F2E31")
		if got := c.took(); len(got) > 0 {
			t.Errorf("written: %v", got)
		}
		c.refuse = "set"
		a.want("2E 0300 09", "7F2E22")
		c.refuse, c.slow = "", 5*time.Second
		if got := a.ask("2E030009"); !strings.HasPrefix(got, "7F2E78 7F2E78") || !strings.HasSuffix(got, " 6E0300") {
			t.Errorf("a slow write: %s", got)
		}
		c.took()
		s.SetValues([]northbound.Value{{ID: "temp", V: 1.0, Q: 0}})
		a.want("220200", "7F2222")
		s.SetStale()
		a.want("220300", "7F2222")
		if st := s.Status(); st.Unit != "7E3" || !st.BusUp || st.Exceptions == 0 {
			t.Errorf("%+v", st)
		}
	})
}

func TestFaults(t *testing.T) {
	bus(t, config(points...), func(t *testing.T, s *Server, c *core, a *asker) {
		s.SetValues([]northbound.Value{q("rpm", 1726.0), q("hot", 0.0), q("dry", 0.0)})
		a.want("1902FF", "59022F")
		a.want("03", "4300")
		s.SetValues([]northbound.Value{q("hot", 1.0)})
		a.want("1902FF", "59022F 0217002F")
		a.want("190101", "59012F010001")
		a.want("07", "4701 0217")
		s.SetValues([]northbound.Value{q("hot", 0.0), q("dry", 1.0)})
		a.want("1902FF", "59022F 02170028 0301112F")
		a.want("190201", "59022F 0301112F")
		a.want("190A", "590A2F 02170028 0301112F")
		a.want("03", "4302 0217 0301")
		a.want("0101", "4101 82 000000")
		a.want("14FFFFFF", "54")
		a.want("1902FF", "59022F 0301112F")
		s.SetValues([]northbound.Value{q("dry", 0.0)})
		a.want("14030111", "54")
		a.want("14123456", "7F1431")
		a.want("1902FF", "59022F")
		a.want("1906030111FF", "7F1912")
	})
}

func TestLiveDataAndEverybodyAsked(t *testing.T) {
	bus(t, config(points...), func(t *testing.T, s *Server, _ *core, a *asker) {
		s.SetValues([]northbound.Value{q("rpm", 1726.0)})
		a.want("0100", "4100 80100000")
		a.want("010C", "410C 1AF8")
		a.want("010D", "7F0112")
		a.want("010C01", "410C1AF8 0100000000")
		everybody := func(data ...byte) string {
			f, err := canbus.NewStandard(0x7DF, append(data, make([]byte, 8-len(data))...))
			if err != nil {
				t.Fatal(err)
			}
			if err := a.bus.Send(t.Context(), &f); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			r, err := a.tp.Receive(ctx)
			if err != nil {
				return "-"
			}
			return strings.ToUpper(hex.EncodeToString(r))
		}
		if got := everybody(2, 1, 0x0C); got != "410C1AF8" {
			t.Errorf("everybody was asked: %s", got)
		}
		if got := everybody(2, 1, 0x0D); got != "-" {
			t.Errorf("everybody was asked for what it has not: %s", got)
		}
	})
}

func TestTheKeyComesBeforeAWrite(t *testing.T) {
	cfg := config(points...)
	cfg.SecurityKey = "0x1A2B3C4D"
	bus(t, cfg, func(t *testing.T, s *Server, c *core, a *asker) {
		s.SetValues([]northbound.Value{q("set", 5.0)})
		a.want("2E030007", "7F2E33")
		a.want("14FFFFFF", "7F1433")
		a.want("220300", "62030005")
		a.want("2701", "7F277F")
		a.want("1003", "5003003201F4")
		a.want("22F186", "62F18603")
		a.want("27021A2B3C4D", "7F2724")
		let := func(key []byte) string {
			r, _ := hex.DecodeString(a.ask("2701"))
			if len(r) != 6 {
				t.Fatalf("seed: %x", r)
			}
			k := bytes.Clone(r[2:])
			for i := range k {
				k[i] ^= key[i]
			}
			return a.ask("2702" + hex.EncodeToString(k))
		}
		if got := let([]byte{1, 2, 3, 4}); got != "7F2735" {
			t.Errorf("a wrong key: %s", got)
		}
		if got := let([]byte{0x1A, 0x2B, 0x3C, 0x4D}); got != "6702" {
			t.Errorf("the key: %s", got)
		}
		a.want("2701", "670100000000")
		a.want("2E030007", "6E0300")
		time.Sleep(6 * time.Second) // nobody says that somebody is there
		a.want("2E030008", "7F2E33")
		if got := c.took(); len(got) != 1 {
			t.Errorf("written: %v", got)
		}
		a.want("1003", "5003003201F4")
		for i, want := range []string{"7F2735", "7F2735", "7F2736"} {
			if got := let([]byte{9, 9, 9, 9}); got != want {
				t.Errorf("wrong key %d: %s", i+1, got)
			}
		}
		a.want("2701", "7F2737")
	})
}

func TestConfig(t *testing.T) {
	for _, c := range []struct {
		say    string
		points []Point
	}{
		{"is text, as long as it is", []Point{{TagID: "a", Address: "did:0200", WireType: "STRING", Bit: -1}, {TagID: "b", Address: "did:0200:9", WireType: "UINT8", Bit: -1}}},
		{"already", []Point{{TagID: "a", Address: "fault:P0217"}, {TagID: "b", Address: "fault:P0217-00"}}},
		{"named by its code", []Point{{TagID: "a", Address: "fault:X"}}},
		{"the control unit has it itself", []Point{{TagID: "a", Address: "did:F186", WireType: "UINT8", Bit: -1}}},
		{"something to ask of a control unit", []Point{{TagID: "a", Address: "routine:0203", WireType: "BOOL", Bit: -1}}},
		{"does not know this one", []Point{{TagID: "a", Address: "pid:A9", WireType: "UINT8", Bit: -1}}},
		{"read, not written", []Point{{TagID: "a", Address: "pid:0C", Writable: true}}},
		{"without another's identifier", []Point{{TagID: "a", Address: "did:0200@7E1", WireType: "UINT8", Bit: -1}}},
	} {
		if err := New(nil, "", t.Logf).SetConfig(config(c.points...)); err == nil || !strings.Contains(err.Error(), c.say) {
			t.Errorf("%s: %v", c.say, err)
		}
	}
	cfg := config()
	cfg.Unit = "7F9"
	if err := New(nil, "", t.Logf).SetConfig(cfg); err == nil {
		t.Error("an identifier that cannot be one was taken")
	}
	cfg.Unit, cfg.SecurityKey = "7E3", "XYZ"
	if err := New(nil, "", t.Logf).SetConfig(cfg); err == nil {
		t.Error("a key that is none was taken")
	}
}
