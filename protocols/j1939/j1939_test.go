// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/j1939bus"
)

func item(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w, BitIndex: -1}
}

func TestAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"spn:190@0": "spn:190@0", " SPN:190 @ 0x00": "spn:190@0", "spn:110": "spn:110", "EEC1.EngSpeed@3": "EEC1.EngSpeed@3", "pgn:0xF004:4@0": "pgn:61444:4@0",
		"pgn:61441:1.5/2": "pgn:61441:1.5/2", "dm1:SPN:110@0": "dm1:spn:110@0", "dm2:count@0": "dm2:count@0", "bus:txErrors": "bus:txErrors",
	} {
		w := pb.WireType_UINT16
		if strings.Contains(strings.ToLower(in), "dm1") {
			w = pb.WireType_BOOL
		}
		if got, err := New().Validate(item(1, in, w)); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, it := range []*pb.Item{
		item(1, "spn:4000000", pb.WireType_UINT16), item(1, "spn:190@254", pb.WireType_UINT16), item(1, "pgn:61185", pb.WireType_BYTES), item(1, "pgn:61444:0", pb.WireType_UINT8),
		item(1, "pgn:61444:1.9/2", pb.WireType_UINT8), item(1, "pgn:65280:1785", pb.WireType_UINT16), item(1, "name", pb.WireType_STRING), item(1, "dm3@0", pb.WireType_STRING),
		item(1, "spn:237@0", pb.WireType_UINT8), item(1, "dm1@0", pb.WireType_UINT8), item(1, "spn:190@0", pb.WireType_BYTES), item(1, "bus:state", pb.WireType_UINT8), item(1, "", pb.WireType_UINT8),
	} {
		if _, err := New().Validate(it); err == nil {
			t.Errorf("%q as %s was taken", it.Address, it.WireType)
		}
	}
}

func TestEveryParameterKeepsItsValue(t *testing.T) {
	if len(parameterOf) < 130 {
		t.Fatalf("%d parameters", len(parameterOf))
	}
	for spn, p := range parameterOf {
		if p.field > 0 {
			continue
		}
		data := slices.Repeat([]byte{0xFF}, length(p.pgn))
		if _, err := p.take(pb.WireType_FLOAT64, data); err != ErrNone && !everyValue[spn] {
			t.Errorf("SPN %d with nothing in it: %v", spn, err)
		}
		most := float64(most(p.bits))
		if p.bits == 2 && !everyValue[spn] {
			most = 1
		}
		for _, raw := range []float64{0, 1, math.Floor(most / 2), most} {
			if p.bits < 8 && p.bits > 2 && raw == most {
				continue
			}
			want := raw*p.scale + p.offset
			if err := p.lay(data, want); err != nil {
				t.Errorf("SPN %d = %v: %v", spn, want, err)
				continue
			}
			got, err := p.take(pb.WireType_FLOAT64, data)
			if err != nil || math.Abs(got.(float64)-want) > p.scale/2 {
				t.Errorf("SPN %d: %v, %v; want %v", spn, got, err, want)
			}
		}
		if p.bits >= 8 && p.lay(data, (most+1)*p.scale+p.offset) == nil {
			t.Errorf("SPN %d took a value past its highest", spn)
		}
	}
}

func TestFaults(t *testing.T) {
	// Low oil pressure lights the red lamp; a sensor's wire is broken. A number past 16 bits keeps its high bits.
	in := []Fault{{SPN: 100, FMI: 1, Count: 3}, {SPN: 110, FMI: 5, Count: 127}, {SPN: 520192 - 1, FMI: 31, Count: 1}}
	data := AppendFaults([]byte{0x10, 0xFF}, in)
	got, err := ReadFaults(data)
	if err != nil || !slices.Equal(got, in) {
		t.Fatalf("%v, %v", got, err)
	}
	for _, none := range [][]byte{AppendFaults([]byte{0, 0xFF}, nil), {0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}} {
		if got, err := ReadFaults(none); err != nil || len(got) != 0 {
			t.Errorf("no faults: %v, %v", got, err)
		}
	}
	if s := in[0].String(); s != "Engine oil pressure (SPN 100): below normal, most severe (FMI 1), 3 times" {
		t.Error(s)
	}
}

// engine is a device on the network that sends what an engine does.
type engine struct {
	t    *testing.T
	node *j1939bus.Node
	mu   sync.Mutex
	got  []j1939bus.Message
	has  map[uint32][]byte // what it answers with when it is asked
	asks map[uint32]int
}

func (e *engine) send(pgn uint32, data ...byte) {
	e.t.Helper()
	if err := e.node.Send(e.t.Context(), j1939bus.Message{PGN: pgn, Priority: 6, Dst: j1939bus.Broadcast, Data: data}); err != nil {
		e.t.Fatal(err)
	}
	synctest.Wait()
}

func (e *engine) last(pgn uint32) *j1939bus.Message {
	synctest.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range slices.Backward(e.got) {
		if m.PGN == pgn {
			return &m
		}
	}
	return nil
}

// onNetwork runs f with a gateway and an engine at address 0 on one bus.
func onNetwork(t *testing.T, settings map[string]any, f func(t *testing.T, c *conn, e *engine)) {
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
		e := &engine{t: t, has: map[uint32][]byte{}, asks: map[uint32]int{}}
		name, _ := j1939bus.Identity{Manufacturer: 10, IdentityNumber: 77}.Name()
		e.node, err = j1939bus.Start(t.Context(), b, j1939bus.Config{Name: name, Address: 0, OnMessage: func(m j1939bus.Message) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.got = append(e.got, m)
		}, Answer: func(pgn uint32) ([]byte, bool) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.asks[pgn]++
			d, ok := e.has[pgn]
			return d, ok
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer e.node.Close()
		config := map[string]any{"interface": "can0", "address": 200, "requestMs": 5000}
		maps.Copy(config, settings)
		text, _ := json.Marshal(config)
		c, err := New().Dial(t.Context(), string(text))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		f(t, c.(*conn), e)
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
		out[i], _ = drv.FromValue(v)
	}
	return out
}

func same(t *testing.T, got []any, want ...any) {
	t.Helper()
	if !slices.EqualFunc(got, want, func(a, b any) bool { return a == b }) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

const bad = uint32(drv.QualityBad)

func TestReadingAnEngine(t *testing.T) {
	onNetwork(t, nil, func(t *testing.T, c *conn, e *engine) {
		e.has[65253] = []byte{0x40, 0x42, 0x0F, 0, 0xFF, 0xFF, 0xFF, 0xFF} // 1,000,000 × 0.05 h
		e.has[65260] = []byte("1HGCM82633A004352*")
		e.has[65259] = []byte("ACME*D13*SN 77**")
		e.send(61444, 0xF1, 130, 150, 0x40, 0x38, 0xFF, 0xF2, 0xFF) // 1800 rpm
		e.send(65262, 125, 0xFF, 0xFE, 0xFE, 0xFF, 0xFF, 0xFF, 0xFF)
		same(t, read(t, c,
			item(0, "spn:190@0", pb.WireType_FLOAT32), item(0, "spn:190", pb.WireType_UINT16), item(0, "pgn:61444:4@0", pb.WireType_UINT16), item(0, "spn:512@0", pb.WireType_INT16),
			item(0, "spn:899@0", pb.WireType_STRING), item(0, "spn:110@0", pb.WireType_INT16), item(0, "spn:174@0", pb.WireType_FLOAT32), item(0, "spn:175@0", pb.WireType_FLOAT32),
			item(0, "pgn:61444:7.1/4@0", pb.WireType_UINT8)),
			1800.0, uint64(1800), uint64(14400), int64(5), "accelerator pedal", int64(85), bad, bad, uint64(2))
		// These it only sends when it is asked, the last in several frames.
		same(t, read(t, c, item(0, "spn:247@0", pb.WireType_FLOAT64), item(0, "spn:237@0", pb.WireType_STRING), item(0, "spn:588@0", pb.WireType_STRING), item(0, "spn:233@0", pb.WireType_STRING)),
			50000.0, "1HGCM82633A004352", "SN 77", bad)
		// One it does not have is refused: the first read waits whether it comes all the same, the next does not, nor asks again.
		same(t, read(t, c, item(0, "spn:96@0", pb.WireType_FLOAT32)), bad)
		from := time.Now()
		same(t, read(t, c, item(0, "spn:96@0", pb.WireType_FLOAT32)), bad)
		if time.Since(from) > time.Second {
			t.Errorf("a refused group took %v", time.Since(from))
		}
		time.Sleep(10 * time.Second)
		read(t, c, item(0, "spn:96@0", pb.WireType_FLOAT32))
		if n := e.asks[65276]; n != 1 {
			t.Errorf("a refused group was asked for %d times", n)
		}
		// One it refuses to be asked for, and sends on its own every second.
		go func() {
			time.Sleep(900 * time.Millisecond)
			_ = e.node.Send(t.Context(), j1939bus.Message{PGN: 65266, Priority: 6, Dst: j1939bus.Broadcast, Data: []byte{200, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}})
		}()
		same(t, read(t, c, item(0, "spn:183@0", pb.WireType_FLOAT64)), 10.0)
		same(t, read(t, c, item(0, "devices", pb.WireType_STRING), item(0, "name@0", pb.WireType_STRING), item(0, "bus:address", pb.WireType_UINT8), item(0, "name@9", pb.WireType_STRING)),
			"0", "000000000140004D: manufacturer 10, function 0, identity number 77", uint64(200), bad)
	})
}

func TestReadingFaults(t *testing.T) {
	onNetwork(t, nil, func(t *testing.T, c *conn, e *engine) {
		points := []*pb.Item{item(0, "dm1:count@0", pb.WireType_UINT16), item(0, "dm1:stop@0", pb.WireType_BOOL), item(0, "dm1:warning@0", pb.WireType_BOOL),
			item(0, "dm1:protect@0", pb.WireType_BOOL), item(0, "dm1:spn:100@0", pb.WireType_BOOL), item(0, "dm1@0", pb.WireType_STRING)}
		e.send(pgnDM1, AppendFaults([]byte{0x13, 0xFF}, []Fault{{SPN: 100, FMI: 1, Count: 1}, {SPN: 110, FMI: 0, Count: 2}, {SPN: 9999, FMI: 12, Count: 1}})...)
		same(t, read(t, c, points...), uint64(3), true, false, bad, true,
			"Engine oil pressure (SPN 100): below normal, most severe (FMI 1); Engine coolant temperature (SPN 110): above normal, most severe (FMI 0), 2 times; SPN 9999: bad device or component (FMI 12)")
		e.send(pgnDM1, AppendFaults([]byte{0, 0xFF}, nil)...)
		same(t, read(t, c, points...), uint64(0), false, false, false, false, "")

		clear := func(address string) *pb.WriteStatus {
			t.Helper()
			st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item(1, address, pb.WireType_BOOL), Value: drv.ToValue(1, true, 0)}})
			if err != nil {
				t.Fatal(err)
			}
			return st[0]
		}
		if st := clear("clear:active@0"); st.Ok || !strings.Contains(st.Error, "does not have parameter group 65235") {
			t.Errorf("a device that cannot clear: %+v", st)
		}
		if st := clear("clear:previous@5"); st.Ok || !strings.Contains(st.Error, "did not answer") {
			t.Errorf("a device that is not there: %+v", st)
		}
	})
}

func TestWriting(t *testing.T) {
	onNetwork(t, nil, func(t *testing.T, c *conn, e *engine) {
		write := func(want string, values map[string]any) {
			t.Helper()
			var ws []*pb.WriteItem
			for _, a := range slices.Sorted(maps.Keys(values)) {
				w := pb.WireType_FLOAT64
				if _, ok := values[a].(string); ok {
					w = pb.WireType_STRING
				}
				ws = append(ws, &pb.WriteItem{Item: item(1, a, w), Value: drv.ToValue(1, values[a], 0)})
			}
			st, err := c.Write(t.Context(), ws)
			if err != nil {
				t.Fatal(err)
			}
			for i, s := range st {
				if s.Ok != (want == "") || !strings.Contains(s.Error, want) {
					t.Errorf("%s: %+v", ws[i].Item.Address, s)
				}
			}
		}
		write("", map[string]any{"spn:695@0": "speed", "spn:898@0": 1500.0})
		m := e.last(0)
		if m == nil || m.Src != 200 || m.Dst != 0 || m.Priority != 3 || !slices.Equal(m.Data, []byte{0xFD, 0xE0, 0x2E, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("speed control: %+v", m)
		}
		write("", map[string]any{"spn:518@0": 50.0}) // the others stay
		if m := e.last(0); !slices.Equal(m.Data, []byte{0xFD, 0xE0, 0x2E, 175, 0xFF, 0xFF, 0xFF, 0xFF}) {
			t.Fatalf("with a torque: % X", m.Data)
		}
		same(t, read(t, c, item(0, "spn:898@0", pb.WireType_FLOAT32)), 1500.0)
		write("", map[string]any{"pgn:61184:20@0": strings.Repeat("long ", 20)}) // over a connection
		if m := e.last(61184); m == nil || len(m.Data) != 119 || string(m.Data[19:23]) != "long" {
			t.Fatalf("a long one: %+v", m)
		}
		write("", map[string]any{"spn:110": 60.0})
		if m := e.last(65262); m == nil || m.Dst != j1939bus.Broadcast || m.Data[0] != 100 {
			t.Fatalf("to everybody: %+v", m)
		}
		// One the device sends too is read from its next message after a write; when none comes, it is what it sent last.
		e.send(61184, 1, 0, 0, 0, 0, 0, 0, 0)
		same(t, read(t, c, item(0, "pgn:61184:1@0", pb.WireType_INT16)), int64(1))
		write("", map[string]any{"pgn:61184:1@0": 7.0})
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = e.node.Send(t.Context(), j1939bus.Message{PGN: 61184, Priority: 6, Dst: j1939bus.Broadcast, Data: []byte{7, 0, 0, 0, 0, 0, 0, 0}})
		}()
		same(t, read(t, c, item(0, "pgn:61184:1@0", pb.WireType_UINT8)), uint64(7))
		write("", map[string]any{"pgn:61184:1@0": 9.0})
		same(t, read(t, c, item(0, "pgn:61184:1@0", pb.WireType_UINT8)), uint64(7))
		write("0 to 8031.875", map[string]any{"spn:898@0": 9000.0})
		write("without the device's address", map[string]any{"spn:110@0": 60.0})
		write("the network's own", map[string]any{"pgn:60928@0": 1.0})
	})
	onNetwork(t, map[string]any{"listenOnly": true}, func(t *testing.T, c *conn, e *engine) {
		st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item(1, "spn:898@0", pb.WireType_FLOAT32), Value: drv.ToValue(1, 1.0, 0)}})
		if err != nil || st[0].Ok || !strings.Contains(st[0].Error, "only listens") {
			t.Errorf("%+v, %v", st, err)
		}
		e.send(61444, 0xFF, 0xFF, 0xFF, 0, 0x10, 0xFF, 0xFF, 0xFF)
		same(t, read(t, c, item(0, "spn:190@0", pb.WireType_UINT16)), uint64(512))
		read(t, c, item(0, "spn:247@0", pb.WireType_UINT16))
		if len(e.asks) > 0 || len(e.got) > 0 {
			t.Errorf("one that listens sent something: %v, %v", e.asks, e.got)
		}
	})
}

func TestSubscribing(t *testing.T) {
	onNetwork(t, map[string]any{"staleMs": 8000}, func(t *testing.T, c *conn, e *engine) {
		e.has[65253] = []byte{20, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF}
		var mu sync.Mutex
		got := map[uint32][]any{}
		stop, err := c.Subscribe(t.Context(), []*pb.Item{item(1, "spn:190@0", pb.WireType_FLOAT64), item(2, "spn:247@0", pb.WireType_FLOAT64), item(3, "spn:96@0", pb.WireType_FLOAT64),
			item(4, "devices", pb.WireType_STRING), item(5, "No.Such", pb.WireType_FLOAT64)}, 1000, func(vals []*pb.Value) {
			mu.Lock()
			defer mu.Unlock()
			for _, v := range vals {
				x, _ := drv.FromValue(v)
				if v.Quality != drv.QualityGood {
					x = v.Quality
				}
				got[v.ItemId] = append(got[v.ItemId], x)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 30 {
			binary.LittleEndian.PutUint16(e.has[65253], uint16(20+i*20))
			e.send(61444, 0xFF, 0xFF, 0xFF, byte(i*8), 0, 0xFF, 0xFF, 0xFF)
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(20 * time.Second)
		stop()
		mu.Lock()
		defer mu.Unlock()
		if n := len(got[1]); n != 31 || got[1][29] != 29.0 || got[1][30] != uint32(drv.QualityStale) {
			t.Errorf("the speed, message by message: %v", got[1])
		}
		if n := len(got[2]); n < 4 || n > 6 || got[2][0] != 21.0 {
			t.Errorf("the hours, asked for: %v", got[2])
		}
		if !slices.Equal(got[3], []any{bad}) || !slices.Equal(got[4], []any{"0"}) || !slices.Equal(got[5], []any{bad}) {
			t.Errorf("%v %v %v", got[3], got[4], got[5])
		}
	})
}

const database = `VERSION ""
BU_: E
BO_ 2364540158 EEC1: 8 E
 SG_ EngSpeed : 24|16@1+ (0.125,0) [0|8031.875] "rpm" G
 SG_ StarterMode : 48|4@1+ (1,0) [0|15] "" G
 SG_ Torque : 16|8@1+ (1,-125) [0|0] "%" G
BO_ 2566848766 Prop: 8 E
 SG_ Page M : 0|8@1+ (1,0) [0|255] "" G
 SG_ First m0 : 8|16@1+ (1,0) [0|65535] "" G
 SG_ Second m1 : 8|16@1+ (1,0) [0|65535] "" G
 SG_ Switch : 32|2@1+ (1,0) [0|3] "" G
VAL_ 2364540158 StarterMode 0 "off" 2 "cranking" 15 "nothing" ;
`

func TestADatabasesSignals(t *testing.T) {
	onNetwork(t, map[string]any{"database": database, "requestMs": 0, "timeoutMs": 100}, func(t *testing.T, c *conn, e *engine) {
		e.send(61444, 0xFF, 0xFF, 0xFF, 0x40, 0x38, 0xFF, 0xF2, 0xFF)
		e.send(65280, 0, 0xFF, 0xFF, 0xFF, 1, 0xFF, 0xFF, 0xFF)
		e.send(65280, 1, 9, 0, 0xFF, 3, 0xFF, 0xFF, 0xFF)
		same(t, read(t, c, item(0, "EEC1.EngSpeed@0", pb.WireType_FLOAT64), item(0, "EEC1.StarterMode@0", pb.WireType_STRING), item(0, "EEC1.Torque@0", pb.WireType_INT16),
			item(0, "Prop.First@0", pb.WireType_UINT16), item(0, "Prop.Second", pb.WireType_UINT16), item(0, "Prop.Switch@0", pb.WireType_BOOL), item(0, "EEC1.No@0", pb.WireType_BOOL)),
			1800.0, "cranking", bad, uint64(65535), uint64(9), bad, bad)
	})
}

func TestBrowsing(t *testing.T) {
	onNetwork(t, map[string]any{"database": database}, func(t *testing.T, c *conn, e *engine) {
		e.has[65260] = []byte("1HGCM82633A004352*")
		e.send(61444, 0xF1, 130, 150, 0x40, 0x38, 0xFF, 0xF2, 0xFF)
		e.send(pgnDM1, AppendFaults([]byte{0, 0xFF}, nil)...)
		got := map[string]*pb.BrowseNode{}
		if err := c.Browse(t.Context(), &pb.BrowseRequest{Depth: 5}, func(n *pb.BrowseNode) error {
			if got[n.Address] != nil {
				t.Errorf("%s is listed twice: %q and %q", n.Address, got[n.Address].Name, n.Name)
			}
			got[n.Address] = n
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for address, name := range map[string]string{"@0": "Engine (0)", "pgn:61444@0": "EEC1 (61444)", "pgn:65260@0": "Vehicle identification (VI)", "spn:190@0": "Engine speed", "EEC1.EngSpeed@0": "EngSpeed", "dm1@0": "Active faults",
			"dm1:stop@0": "Stop lamp", "clear:active@0": "Clear the active faults", "spn:237@0": "Vehicle identification number", "bus:state": "state", "devices": "devices"} {
			if got[address] == nil || got[address].Name != name {
				t.Errorf("%s: %v", address, got[address])
			}
		}
		for _, p := range Parameters() {
			if titles[p.Group] == "" {
				t.Errorf("group %s has no name in words", p.Group)
			}
		}
		for address, n := range got {
			if n.HasChildren && n.Readable {
				t.Errorf("%s opens, and is a value too: a click on it does one of them", address)
			}
			if n.Readable {
				if a, err := New().Validate(item(1, address, n.WireType)); err != nil || a != address {
					t.Errorf("%s as it is offered: %q, %v", address, a, err)
				}
			}
		}
		if n := got["spn:190@0"]; n.Unit != "rpm" || got["spn:2432@0"].Description != "SPN 2432, the device has no value for it now" || got["spn:1675@0"].ValueTexts == nil {
			t.Errorf("%v", n)
		}
	})
}

// Each level a person opens is a browse of its own, on a connection that has heard nothing yet.
func TestBrowsingADeviceByItself(t *testing.T) {
	onNetwork(t, map[string]any{}, func(t *testing.T, c *conn, e *engine) {
		e.has[65260] = []byte("1HGCM82633A004352*")
		go func() {
			time.Sleep(time.Second)
			e.send(pgnDM1, AppendFaults([]byte{0, 0xFF}, nil)...)
		}()
		got := map[string]string{}
		if err := c.Browse(t.Context(), &pb.BrowseRequest{From: "@0", Depth: 1}, func(n *pb.BrowseNode) error {
			got[n.Address] = n.Name
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		under := 0
		if err := c.Browse(t.Context(), &pb.BrowseRequest{From: "faults:active@0", Depth: 1}, func(n *pb.BrowseNode) error {
			if n.Parent != "faults:active@0" {
				t.Errorf("%s is under %q", n.Address, n.Parent)
			}
			under++
			return nil
		}); err != nil || under != 7 {
			t.Errorf("%d under the faults: %v", under, err)
		}
		if got["faults:active@0"] != "Faults now" || got["pgn:65260@0"] != "Vehicle identification (VI)" {
			t.Errorf("%v", got)
		}
	})
}

func TestSettings(t *testing.T) {
	for want, settings := range map[string]string{
		"CAN interface is not set": `{}`, "0 to 253, not 254": `{"interface":"can0","address":254}`, "manufacturer code is 0 to 2047": `{"interface":"can0","manufacturer":2048}`,
		"requestMs": `{"interface":"can0","requestMs":-1}`, "byteOrder": `{"interface":"can0","byteOrder":"middle"}`,
	} {
		if _, err := New().Dial(t.Context(), settings); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", settings, err)
		}
	}
}

// A network takes one device of a name and an address: a test or a browse beside a connection is on it as the same one.
func TestAConnectionBesideAnotherIsTheSameDevice(t *testing.T) {
	onNetwork(t, map[string]any{"fixedAddress": true}, func(t *testing.T, c *conn, e *engine) {
		dial := func(settings string) *conn {
			t.Helper()
			other, err := New().Dial(t.Context(), settings)
			if err != nil {
				t.Fatal(err)
			}
			return other.(*conn)
		}
		const same1 = `{"interface": "can0", "address": 200, "requestMs": 5000, "fixedAddress": true}`
		beside := dial(same1)
		if beside.node != c.node || len(places.of) != 1 {
			t.Fatalf("%d places", len(places.of))
		}
		e.send(65262, 100, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
		for _, c := range []*conn{c, beside} {
			same(t, read(t, c, item(1, "spn:110@0", pb.WireType_FLOAT64)), 60.0)
		}
		_ = beside.Close()
		_ = beside.Close()
		if a, err := c.node.Address(); err != nil || a != 200 || c.gone() != nil {
			t.Errorf("after the other is closed: %d, %v", a, err)
		}
		// Another connection with an address of its own is another device, of another name.
		third := dial(`{"interface": "can0", "address": 201}`)
		time.Sleep(time.Second)
		for want, c := range map[uint8]*conn{200: c, 201: third} {
			if a, err := c.node.Address(); err != nil || a != want {
				t.Errorf("%d: %d, %v", want, a, err)
			}
		}
		if n := len(e.node.Peers()); n != 2 {
			t.Errorf("the engine sees %d devices", n)
		}
		_ = third.Close()
		_ = c.Close()
		if len(places.of) != 0 {
			t.Errorf("%d places are kept", len(places.of))
		}
		again := dial(same1)
		defer again.Close()
		if a, err := again.node.Address(); err != nil || a != 200 {
			t.Errorf("opened again: %d, %v", a, err)
		}
	})
}

// Who opens it for all may give up: the others do not.
func TestWhoOpensAPlaceMayGiveUp(t *testing.T) {
	onNetwork(t, nil, func(t *testing.T, _ *conn, _ *engine) {
		const settings = `{"interface": "can0", "address": 210}`
		first, stop := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := New().Dial(first, settings); !errors.Is(err, context.Canceled) {
				t.Errorf("who gave up: %v", err)
			}
		})
		synctest.Wait()
		wg.Go(func() {
			c, err := New().Dial(t.Context(), settings)
			if err != nil {
				t.Errorf("who did not: %v", err)
				return
			}
			_ = c.Close()
		})
		time.Sleep(100 * time.Millisecond)
		stop()
		wg.Wait()
	})
}

func TestValuesOfOneMessageWrittenAtOnce(t *testing.T) {
	onNetwork(t, nil, func(t *testing.T, c *conn, e *engine) {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: item(1, "pgn:65280:"+string(rune('1'+i)), pb.WireType_UINT8), Value: drv.ToValue(1, uint64(i), 0)}})
				if err != nil || !st[0].Ok {
					t.Errorf("%v, %v", st, err)
				}
			})
		}
		wg.Wait()
		if m := e.last(65280); m == nil || !slices.Equal(m.Data, []byte{0, 1, 2, 3, 4, 5, 6, 7}) {
			t.Errorf("%+v", m)
		}
	})
}

func TestTheGatewayHasANameForEachThingItIs(t *testing.T) {
	reader, _ := Station{Address: 10}.Name(AsReader)
	device, _ := Station{Address: 10}.Name(AsDevice)
	if reader == device {
		t.Errorf("both are %v", reader)
	}
}
