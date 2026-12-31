// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type core struct {
	mu     sync.Mutex
	writes []string
	refuse string
}

func (c *core) WriteTag(_ context.Context, tag string, v any, client string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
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

// way is the device's to the bus.
var way *blocked

// network runs f with the device, whose map is points, and a bus to put others on.
func network(t *testing.T, points []Point, f func(t *testing.T, s *Server, c *core, join func(address uint8) *other)) {
	synctest.Test(t, func(t *testing.T) {
		vb := virtual.New(virtual.Config{})
		defer vb.Close()
		c := &core{}
		s := New(c, t.Logf)
		s.open = func(context.Context, canlink.Link) (canbus.Transport, error) {
			p, err := vb.Open()
			way = &blocked{Transport: p}
			return way, err
		}
		s.up = func(canlink.Link) error { return nil }
		s.manage = func(canlink.Link, string, can.Managed) error { return nil }
		if err := s.SetConfig(config(points...)); err != nil {
			t.Fatal(err)
		}
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		var closers []func()
		defer func() {
			for _, c := range closers {
				c()
			}
		}()
		f(t, s, c, func(address uint8) *other {
			p, err := vb.Open()
			if err != nil {
				t.Fatal(err)
			}
			b, err := canbus.NewBus(p)
			if err != nil {
				t.Fatal(err)
			}
			o := &other{t: t}
			name, _ := j1939bus.Identity{IdentityNumber: uint32(address) + 1000}.Name()
			if o.node, err = j1939bus.Start(t.Context(), b, j1939bus.Config{Name: name, Address: address, OnMessage: o.take}); err != nil {
				t.Fatal(err)
			}
			closers = append(closers, func() { o.node.Close(); _ = b.Close() })
			return o
		})
	})
}

func config(points ...Point) Config {
	for i := range points {
		if points[i].Path == "" {
			points[i].Path = "Tags/" + points[i].TagID
		}
	}
	return Config{Version: 1, Link: canlink.Link{Interface: "can0"}, Station: j1939.Station{Address: 10}, Database: database, Points: points}
}

const database = `VERSION ""
BU_: E
BO_ 2566848766 Prop: 8 E
 SG_ Level : 0|16@1+ (0.1,0) [0|100] "%" G
 SG_ On : 16|2@1+ (1,0) [0|3] "" G
BA_DEF_ BO_ "GenMsgCycleTime" INT 0 65535;
BA_ "GenMsgCycleTime" BO_ 2566848766 200;
`

type other struct {
	t    *testing.T
	node *j1939bus.Node
	mu   sync.Mutex
	got  []j1939bus.Message
}

func (o *other) take(m j1939bus.Message) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, m)
}

// heard are the messages of a group since the last time.
func (o *other) heard(pgn uint32) []j1939bus.Message {
	synctest.Wait()
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []j1939bus.Message
	o.got = slices.DeleteFunc(o.got, func(m j1939bus.Message) bool {
		if m.PGN == pgn {
			out = append(out, m)
		}
		return m.PGN == pgn
	})
	return out
}

func (o *other) send(m j1939bus.Message) {
	o.t.Helper()
	if err := o.node.Send(o.t.Context(), m); err != nil {
		o.t.Fatal(err)
	}
	synctest.Wait()
}

func value(id string, v any) northbound.Value { return northbound.Value{ID: id, V: v, Q: 192} }

func TestTheDeviceSendsItsTags(t *testing.T) {
	network(t, []Point{
		{TagID: "speed", Address: "spn:190", Direction: dirTransmit, Send: sendCycle, PeriodMs: 100},
		{TagID: "torque", Address: "spn:513", Direction: dirTransmit, Send: sendRequest},
		{TagID: "level", Address: "Prop.Level", Direction: dirTransmit, Send: sendCycle},
		{TagID: "on", Address: "Prop.On", Direction: dirTransmit, Send: sendCycle},
		{TagID: "raw", Address: "pgn:65281:3", WireType: "uint16", Direction: dirTransmit, Send: sendChange},
		{TagID: "hours", Address: "spn:247", Direction: dirTransmit, Send: sendRequest},
		{TagID: "make", Address: "spn:586", Direction: dirTransmit, Send: sendRequest},
		{TagID: "serial", Address: "spn:588", Direction: dirTransmit, Send: sendRequest},
		{TagID: "ask", Address: "spn:898@0", Direction: dirTransmit, Send: sendChange},
	}, func(t *testing.T, s *Server, _ *core, join func(uint8) *other) {
		o := join(0)
		time.Sleep(time.Second)
		if got := o.heard(61444); len(got) != 0 {
			t.Fatalf("sent without a value: %v", got)
		}
		s.SetValues([]northbound.Value{value("speed", 1800.0), value("level", 50.0), value("on", 1.0), value("raw", 258.0), value("hours", 100.0), value("make", "ACME"),
			value("serial", "SN 7"), value("ask", 1200.0)})
		time.Sleep(1050 * time.Millisecond)
		speed := o.heard(61444)
		if n := len(speed); n < 10 || n > 11 || speed[0].Priority != 3 || speed[0].Src != 10 || !bytes.Equal(speed[0].Data, []byte{0xFF, 0xFF, 0xFF, 0x40, 0x38, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("the speed: %d times %+v", n, speed)
		}
		if got := o.heard(65280); len(got) != 5 || !bytes.Equal(got[0].Data, []byte{0xF4, 1, 0xFD, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("the database's, every 200 ms: %d times %+v", len(got), got)
		}
		if got := o.heard(65281); len(got) != 1 || !bytes.Equal(got[0].Data, []byte{0xFF, 0xFF, 2, 1, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("on a change: %+v", got)
		}
		if got := o.heard(0); len(got) != 1 || got[0].Dst != 0 || got[0].Data[1] != 0x80 || got[0].Data[2] != 0x25 {
			t.Fatalf("to one device: %+v", got)
		}
		// Asked for: the hours, and what it is, which takes several frames. What it does not have it refuses.
		for _, pgn := range []uint32{65253, 65259, 65262} {
			if err := o.node.Request(t.Context(), pgn, 10); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Second)
		if got := o.heard(65253); len(got) != 1 || !bytes.Equal(got[0].Data, []byte{0xD0, 7, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("the hours: %+v", got)
		}
		if got := o.heard(65259); len(got) != 1 || string(got[0].Data) != "ACME**SN 7**" {
			t.Fatalf("what it is: %+v", got)
		}
		if got := o.heard(j1939bus.PGNAck); len(got) != 1 {
			t.Fatalf("a refusal: %+v", got)
		}
		// A value that is not good is sent as none; with no good one the group stays away, and with a silent core all do.
		o.heard(65280)
		s.SetValues([]northbound.Value{{ID: "level", V: 50.0, Q: 24}, {ID: "speed", Q: 24}})
		o.heard(61444)
		time.Sleep(time.Second)
		if got := o.heard(65280); len(got) < 4 || !bytes.Equal(got[len(got)-1].Data, []byte{0xFF, 0xFF, 0xFD, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("one of two bad: %+v", got)
		}
		if got := o.heard(61444); len(got) == 0 || !bytes.Equal(got[len(got)-1].Data, bytes.Repeat([]byte{0xFF}, 8)) {
			t.Fatalf("with no good value: %+v", got)
		}
		s.SetStale()
		time.Sleep(time.Second)
		if got := o.heard(65280); len(got) != 0 {
			t.Fatalf("with a silent core: %+v", got)
		}
		if st := s.Status(); st.Address != 10 || !st.BusUp || st.Answered != 2 || st.Sent < 15 {
			t.Errorf("%+v", st)
		}
	})
}

func TestTheDeviceReportsFaults(t *testing.T) {
	network(t, []Point{
		{TagID: "hot", Address: "fault:110/0:stop", Direction: dirTransmit},
		{TagID: "low", Address: "fault:100/1", Direction: dirTransmit},
	}, func(t *testing.T, s *Server, _ *core, join func(uint8) *other) {
		o := join(0)
		s.SetValues([]northbound.Value{value("hot", 0.0), value("low", 0.0)})
		time.Sleep(3 * time.Second)
		if got := o.heard(j1939.Faults); len(got) != 1 || got[0].Data[0] != 0 {
			t.Fatalf("without faults it says so once: %+v", got)
		}
		s.SetValues([]northbound.Value{value("low", 1.0)})
		s.SetValues([]northbound.Value{value("hot", 1.0)})
		time.Sleep(3 * time.Second)
		got := o.heard(j1939.Faults)
		if len(got) < 4 || len(got) > 6 {
			t.Fatalf("%d messages: at each change, and every second", len(got))
		}
		faults, err := j1939.ReadFaults(got[len(got)-1].Data)
		if want := []j1939.Fault{{SPN: 110, FMI: 0, Count: 1}, {SPN: 100, FMI: 1, Count: 1}}; err != nil || !slices.Equal(faults, want) || got[len(got)-1].Data[0] != 0x14 {
			t.Fatalf("%v, lamps %X, %v", faults, got[len(got)-1].Data[0], err)
		}
		s.SetValues([]northbound.Value{value("low", 0.0), value("hot", 0.0)})
		time.Sleep(3 * time.Second)
		if got := o.heard(j1939.Faults); len(got) != 1 {
			t.Fatalf("their end is said once: %+v", got)
		}
		// Asked for the faults that were, and to clear them.
		ask := func(pgn uint32, to uint8) []j1939bus.Message {
			t.Helper()
			o.heard(j1939.PreviousFaults)
			o.heard(j1939bus.PGNAck)
			if err := o.node.Request(t.Context(), pgn, to); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			return append(o.heard(j1939.PreviousFaults), o.heard(j1939bus.PGNAck)...)
		}
		previous := func(want ...j1939.Fault) {
			t.Helper()
			if got := ask(j1939.PreviousFaults, 10); len(got) != 1 {
				t.Fatalf("%+v", got)
			} else if faults, err := j1939.ReadFaults(got[0].Data); err != nil || !slices.Equal(faults, want) {
				t.Fatalf("%v, %v", faults, err)
			}
		}
		previous(j1939.Fault{SPN: 110, FMI: 0, Count: 1}, j1939.Fault{SPN: 100, FMI: 1, Count: 1})
		s.SetValues([]northbound.Value{value("hot", 1.0)})
		previous(j1939.Fault{SPN: 100, FMI: 1, Count: 1})
		if got := ask(j1939.ClearPrevious, 10); len(got) != 1 || got[0].PGN != j1939bus.PGNAck || got[0].Data[0] != 0 {
			t.Fatalf("cleared: %+v", got)
		}
		previous()
		o.heard(j1939.Faults)
		if got := ask(j1939.ClearActive, 10); len(got) != 1 || got[0].Data[0] != 0 {
			t.Fatalf("cleared: %+v", got)
		}
		time.Sleep(time.Second)
		got = o.heard(j1939.Faults) // its tag is still true: it stays, as one that came once
		if faults, err := j1939.ReadFaults(got[len(got)-1].Data); err != nil || !slices.Equal(faults, []j1939.Fault{{SPN: 110, FMI: 0, Count: 1}}) {
			t.Fatalf("%v, %v", faults, err)
		}
		if got := ask(j1939.ClearPrevious, j1939bus.Broadcast); len(got) != 0 {
			t.Fatalf("asked of everybody, it says nothing: %+v", got)
		}
	})
}

func TestTheDeviceTakesValues(t *testing.T) {
	network(t, []Point{
		{TagID: "asked", Address: "spn:898", Direction: dirReceive},
		{TagID: "coolant", Address: "spn:110@0", Direction: dirReceive},
		{TagID: "text", DataType: "string", Address: "pgn:61184:2", WireType: "string", Direction: dirReceive},
	}, func(t *testing.T, s *Server, c *core, join func(uint8) *other) {
		c.refuse = "coolant"
		engine, tool := join(0), join(249)
		tool.send(j1939bus.Message{PGN: 0, Dst: 10, Data: []byte{0xFF, 0x80, 0x25, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}})
		tool.send(j1939bus.Message{PGN: 0, Dst: 0, Data: []byte{0xFF, 0x00, 0x10, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}}) // for the engine
		hot := j1939bus.Message{PGN: 65262, Dst: 0xFF, Data: []byte{140, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}}
		tool.send(hot) // not from the engine
		engine.send(hot)
		if got := c.took(); !slices.Equal(got, []string{"asked=1200 from address 249", "coolant=100 from address 0"}) {
			t.Fatalf("%q", got)
		}
		engine.send(hot) // it was refused: tried again
		tool.send(j1939bus.Message{PGN: 0, Dst: 10, Data: []byte{0xFF, 0x80, 0x25, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}})
		tool.send(j1939bus.Message{PGN: 61184, Dst: 10, Data: append([]byte{1}, "start the pump now"...)})
		time.Sleep(time.Second)
		if got := c.took(); !slices.Equal(got, []string{"coolant=100 from address 0", `text="start the pump now" from address 249`}) {
			t.Fatalf("%q", got)
		}
		if st := s.Status(); st.Received != 5 {
			t.Errorf("%+v", st)
		}
	})
}

func TestANewConfig(t *testing.T) {
	network(t, []Point{{TagID: "a", Address: "spn:190", Direction: dirTransmit, Send: sendCycle, PeriodMs: 100}}, func(t *testing.T, s *Server, _ *core, join func(uint8) *other) {
		o := join(0)
		s.SetValues([]northbound.Value{value("a", 80.0)})
		cfg := config(Point{TagID: "a", Address: "spn:110", Direction: dirTransmit, Send: sendCycle, PeriodMs: 100})
		cfg.Version, cfg.Station.Address = 2, 30
		time.Sleep(time.Second)
		if err := s.SetConfig(cfg); err != nil {
			t.Fatal(err)
		}
		o.heard(61444)
		time.Sleep(time.Second)
		if got := o.heard(65262); len(got) < 9 || got[0].Src != 30 || got[0].Data[0] != 120 || len(o.heard(61444)) != 0 || s.Version() != 2 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestWhatADeviceCannotServe(t *testing.T) {
	for want, change := range map[string]func(*Config){
		"does not only listen":    func(c *Config) { c.Station.ListenOnly = true },
		"0 to 253":                func(c *Config) { c.Station.Address = 254 },
		"goes to everybody":       func(c *Config) { c.Points[0].Address = "spn:190@0" },
		"a value of the network":  func(c *Config) { c.Points[0].Address = "dm1:count" },
		"the network's own":       func(c *Config) { c.Points[0].Address, c.Points[0].WireType = "pgn:60928:1", "uint8" },
		"is not a fault":          func(c *Config) { c.Points[0].Address = "fault:110" },
		"a failure mode's 0 to":   func(c *Config) { c.Points[0].Address = "fault:110/32" },
		"sent, not received":      func(c *Config) { c.Points[0].Address, c.Points[0].Direction = "fault:110/1", dirReceive },
		"transmits or receives":   func(c *Config) { c.Points[0].Direction = "sideways" },
		"cycle, change or requ":   func(c *Config) { c.Points[0].Send = "sometimes" },
		"every 10 ms to 1 hour":   func(c *Config) { c.Points[0].PeriodMs = 5 },
		"has no message Nowhere":  func(c *Config) { c.Points[0].Address = "Nowhere.X" },
		"is not a wire type":      func(c *Config) { c.Points[0].Address, c.Points[0].WireType = "pgn:65280:1", "word" },
		"is not a parameter grou": func(c *Config) { c.Points[0].Address, c.Points[0].WireType = "pgn:999999:1", "uint8" },
	} {
		cfg := config(Point{TagID: "a", Address: "spn:190", Direction: dirTransmit, Send: sendCycle})
		change(&cfg)
		if err := New(&core{}, t.Logf).SetConfig(cfg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// What the device sends, the gateway's own driver reads.
func TestTheDriverReadsTheDevice(t *testing.T) {
	network(t, []Point{
		{TagID: "speed", Address: "spn:190", Direction: dirTransmit, Send: sendCycle, PeriodMs: 100},
		{TagID: "vin", Address: "spn:237", Direction: dirTransmit, Send: sendRequest},
		{TagID: "hot", Address: "fault:110/0", Direction: dirTransmit},
	}, func(t *testing.T, s *Server, _ *core, _ func(uint8) *other) {
		s.SetValues([]northbound.Value{value("speed", 900.0), value("vin", "1HGCM82633A004352"), value("hot", 1.0)})
		old := canlink.Transports
		defer func() { canlink.Transports = old }()
		canlink.Transports.SocketCAN = func(string, string) (canbus.Transport, error) { return s.open(t.Context(), canlink.Link{}) }
		canlink.Transports.Up = func(string) error { return nil }
		c, err := j1939.New().Dial(t.Context(), `{"interface":"can0","address":200,"requestMs":5000}`)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		vals, err := c.Read(t.Context(), []*pb.Item{{ItemId: 1, Address: "spn:190@10", WireType: pb.WireType_FLOAT64}, {ItemId: 2, Address: "spn:237@10", WireType: pb.WireType_STRING},
			{ItemId: 3, Address: "dm1:spn:110@10", WireType: pb.WireType_BOOL}})
		if err != nil {
			t.Fatal(err)
		}
		for i, want := range []any{900.0, "1HGCM82633A004352", true} {
			if got, _ := drv.FromValue(vals[i]); got != want || vals[i].Quality != drv.QualityGood {
				t.Errorf("%v, quality %d; want %v", got, vals[i].Quality, want)
			}
		}
	})
}

// blocked is a way to the bus on which nothing goes out while it is on.
type blocked struct {
	canbus.Transport
	on atomic.Bool
}

func (b *blocked) Send(ctx context.Context, f *canbus.Frame) error {
	if b.on.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return b.Transport.Send(ctx, f)
}

func TestTheValuesDoNotWaitForTheBus(t *testing.T) {
	network(t, []Point{
		{TagID: "make", Address: "spn:586", Direction: dirTransmit, Send: sendChange},
		{TagID: "raw", Address: "pgn:65281:3", WireType: "uint16", Direction: dirTransmit, Send: sendChange},
		{TagID: "hot", Address: "fault:110/0", Direction: dirTransmit},
	}, func(t *testing.T, s *Server, _ *core, join func(uint8) *other) {
		o := join(0)
		began := time.Now()
		s.SetValues([]northbound.Value{value("make", "A MAKER WITH A LONG NAME"), value("raw", 1.0)})
		s.SetValues([]northbound.Value{value("raw", 2.0)})
		if d := time.Since(began); d != 0 {
			t.Errorf("the values waited %v", d)
		}
		time.Sleep(time.Second)
		if got := o.heard(65259); len(got) != 1 || !strings.HasPrefix(string(got[0].Data), "A MAKER WITH A LONG NAME*") {
			t.Errorf("%+v", got)
		}
		if got := o.heard(65281); len(got) == 0 || got[len(got)-1].Data[2] != 2 {
			t.Errorf("%+v", got)
		}
		// What cannot be sent now is sent when it can; and that there are no faults any more is said until it was heard.
		s.SetValues([]northbound.Value{value("hot", 1.0)})
		time.Sleep(1500 * time.Millisecond)
		o.heard(j1939.Faults)
		way.on.Store(true)
		s.SetValues([]northbound.Value{value("raw", 3.0), value("hot", 0.0)})
		time.Sleep(25 * time.Second)
		if got := append(o.heard(65281), o.heard(j1939.Faults)...); len(got) != 0 {
			t.Fatalf("%+v", got)
		}
		way.on.Store(false)
		time.Sleep(25 * time.Second)
		if got := o.heard(65281); len(got) != 1 || got[0].Data[2] != 3 {
			t.Errorf("%+v", got)
		}
		if got := o.heard(j1939.Faults); len(got) != 1 || got[0].Data[0] != 0 {
			t.Errorf("%+v", got)
		}
	})
}
