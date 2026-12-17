// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/otfabric/go-s7comm/client"
	"github.com/otfabric/go-s7comm/model"
	"github.com/otfabric/go-s7comm/wire"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is gateway-core's side of the server: its internal API and /api/v1/live.
type fakeCore struct {
	mu     sync.Mutex
	cfg    Config
	writes []map[string]any
	// refuse is how core answers a write to a tag (an item code), absent: written.
	refuse map[string]int
	// readBack is the value core answers a write to a tag with (absent: what was written).
	readBack map[string]any
	status   []northbound.Status
	live     chan []northbound.Value
}

func (f *fakeCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(northbound.Header) != "secret" {
		http.Error(w, `{"message":"Not this gateway's S7 server."}`, http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/api/v1/live" {
		f.serveLive(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/api/v1/s7-server/internal/config":
		reply(f.cfg)
	case "/api/v1/s7-server/internal/version":
		reply(map[string]int{"version": f.cfg.Version})
	case "/api/v1/s7-server/internal/status":
		var st northbound.Status
		_ = json.NewDecoder(r.Body).Decode(&st)
		f.status = append(f.status, st)
		w.WriteHeader(http.StatusNoContent)
	case "/api/v1/s7-server/internal/write":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.writes = append(f.writes, in)
		id, _ := in["tagId"].(string)
		if code, ok := f.refuse[id]; ok {
			reply(map[string]any{"ok": false, "code": code, "error": "refused"})
			return
		}
		v := in["value"]
		if b, ok := f.readBack[id]; ok {
			v = b
		}
		reply(map[string]any{"ok": true, "value": v, "quality": 192})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCore) serveLive(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx := r.Context()
	if _, msg, err := ws.Read(ctx); err != nil || !strings.Contains(string(msg), `"ids":"*"`) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case vals := <-f.live:
			b, _ := json.Marshal(map[string]any{"type": "values", "values": vals})
			if ws.Write(ctx, websocket.MessageText, b) != nil {
				return
			}
		}
	}
}

func (f *fakeCore) setConfig(c Config) {
	f.mu.Lock()
	f.cfg = c
	f.mu.Unlock()
}

func (f *fakeCore) written() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.writes...)
}

// points is the map the tests serve.
var points = []Point{
	{TagID: "level", Address: "%DB1.DBW0", WireType: "int16", Path: "Tank/level", DataType: "int", Writable: true},
	{TagID: "temp", Address: "%DB1.DBD2", WireType: "float32", Path: "Tank/temp", DataType: "float", Writable: true},
	{TagID: "name", Address: "%DB1.DBB6", WireType: "string", S7Type: "STRING", StringLength: 8, Path: "Tank/name", DataType: "string"},
	{TagID: "run", Address: "%M0.1", WireType: "bool", Path: "Pump/run", DataType: "bool", Writable: true},
	{TagID: "stop", Address: "%M0.2", WireType: "bool", Path: "Pump/stop", DataType: "bool", Writable: true},
	{TagID: "alarm", Address: "%I0.0", WireType: "bool", Path: "Pump/alarm", DataType: "bool"},
	{TagID: "speed", Address: "%QW2", WireType: "uint16", Path: "Pump/speed", DataType: "int", Writable: true},
	{TagID: "starts", Address: "%C3", WireType: "int32", Path: "Pump/starts", DataType: "int"},
	{TagID: "delay", Address: "%T1", WireType: "int32", S7Type: "S5TIME", Path: "Pump/delay", DataType: "int"},
}

var values = []northbound.Value{
	{ID: "level", V: 1234.0, Q: 192}, {ID: "temp", V: 21.5, Q: 192}, {ID: "name", V: "north", Q: 192},
	{ID: "run", V: true, Q: 192}, {ID: "stop", V: false, Q: 192}, {ID: "alarm", V: true, Q: 192},
	{ID: "speed", V: 1500.0, Q: 192}, {ID: "starts", V: 42.0, Q: 192}, {ID: "delay", V: 2500.0, Q: 192},
}

type rig struct {
	core *fakeCore
	port int
	stop context.CancelFunc
	done chan error
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// newRig runs the server as the agent does (Run) against a fake core, with the test map, and sends the values.
func newRig(t *testing.T, cfg Config, send bool) *rig {
	t.Helper()
	f := &fakeCore{cfg: cfg, refuse: map[string]int{}, readBack: map[string]any{}, live: make(chan []northbound.Value, 8)}
	hs := httptest.NewServer(f)
	t.Cleanup(hs.Close)
	r := &rig{core: f, port: freePort(t), done: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	c := &northbound.Core{URL: hs.URL, Token: "secret", Name: "s7-server", HTTP: &http.Client{Timeout: 5 * time.Second}}
	go func() { r.done <- Run(ctx, c, "test", r.port, t.Logf) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not end")
		}
	})
	if send {
		f.live <- values
	}
	return r
}

func (r *rig) dial(t *testing.T) *client.Client {
	t.Helper()
	c := client.New("127.0.0.1", client.WithPort(r.port), client.WithRackSlot(0, 1), client.WithTimeout(2*time.Second))
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := c.Connect(context.Background())
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connect: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// eventually retries f until it holds or 8 s pass (the status is reported every 5 s).
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("not so after 8 s: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func read(t *testing.T, c *client.Client, a model.Address) *client.ReadResult {
	t.Helper()
	res, err := c.ReadArea(context.Background(), a)
	if err != nil {
		t.Fatalf("read %+v: %v", a, err)
	}
	return res
}

func db1(start, size int) model.Address {
	return model.Address{Area: model.AreaDB, DBNumber: 1, Start: start, Size: size}
}

func itemCode(err error) byte {
	if e, ok := errors.AsType[*wire.S7Error](err); ok {
		return e.Code
	}
	return 0
}

func TestServer_ReadsLiveValuesInEveryArea(t *testing.T) {
	r := newRig(t, Config{Version: 1, Points: points}, true)
	c := r.dial(t)
	ctx := context.Background()
	eventually(t, "DB1 holds the values", func() bool { return read(t, c, db1(0, 6)).Err() == nil })
	b := read(t, c, db1(0, 16)).Data
	if got := int16(binary.BigEndian.Uint16(b[0:2])); got != 1234 {
		t.Errorf("DB1.DBW0 = %d", got)
	}
	if got := math.Float32frombits(binary.BigEndian.Uint32(b[2:6])); got != 21.5 {
		t.Errorf("DB1.DBD2 = %v", got)
	}
	if !bytes.Equal(b[6:13], []byte{8, 5, 'n', 'o', 'r', 't', 'h'}) {
		t.Errorf("STRING at DB1.DBB6 = % x", b[6:16])
	}
	for addr, want := range map[model.BitAddress]bool{
		{Area: model.AreaMerkers, ByteOffset: 0, BitOffset: 1}: true,
		{Area: model.AreaMerkers, ByteOffset: 0, BitOffset: 2}: false,
		{Area: model.AreaInputs, ByteOffset: 0, BitOffset: 0}:  true,
	} {
		got, err := c.ReadBit(ctx, addr)
		if err != nil || got != want {
			t.Errorf("bit %+v = %v, %v", addr, got, err)
		}
	}
	if got := binary.BigEndian.Uint16(read(t, c, model.Address{Area: model.AreaOutputs, Start: 2, Size: 2}).Data); got != 1500 {
		t.Errorf("QW2 = %d", got)
	}
	if got := read(t, c, model.Address{Area: model.AreaCounter, Start: 3, Size: 1}).Data; !bytes.Equal(got, []byte{0x00, 0x42}) {
		t.Errorf("C3 = % x, want BCD 042", got)
	}
	if got := read(t, c, model.Address{Area: model.AreaTimer, Start: 1, Size: 1}).Data; !bytes.Equal(got, []byte{0x02, 0x50}) {
		t.Errorf("T1 = % x, want S5TIME 250 × 10 ms", got)
	}
	// Values that change come in as they change.
	r.core.live <- []northbound.Value{{ID: "level", V: -7.0, Q: 192}}
	eventually(t, "DB1.DBW0 = -7", func() bool {
		return int16(binary.BigEndian.Uint16(read(t, c, db1(0, 2)).Data)) == -7
	})
}

func TestServer_RefusesValuesThatAreNotGood(t *testing.T) {
	r := newRig(t, Config{Version: 1, Points: points}, false)
	c := r.dial(t)
	// Before core's first values nothing mapped is answered; an unmapped byte is.
	if res := read(t, c, db1(0, 2)); res.ReturnCode != wire.RetCodeHWFault {
		t.Errorf("before any value: code %#x, want 0x01", res.ReturnCode)
	}
	r.core.live <- values
	eventually(t, "values taken", func() bool { return read(t, c, db1(0, 2)).Err() == nil })
	r.core.live <- []northbound.Value{{ID: "temp", V: nil, Q: 0}, {ID: "speed", V: 70000.0, Q: 192}}
	eventually(t, "a bad value refused", func() bool { return read(t, c, db1(2, 4)).ReturnCode == wire.RetCodeHWFault })
	if res := read(t, c, db1(0, 6)); res.ReturnCode != wire.RetCodeHWFault {
		t.Errorf("a read reaching a bad value: code %#x", res.ReturnCode)
	}
	if res := read(t, c, db1(0, 2)); res.Err() != nil {
		t.Errorf("a good value next to it: code %#x", res.ReturnCode)
	}
	// 70000 does not fit a uint16: refused, not wrapped.
	if res := read(t, c, model.Address{Area: model.AreaOutputs, Start: 2, Size: 2}); res.ReturnCode != wire.RetCodeHWFault {
		t.Errorf("a value that does not fit: code %#x", res.ReturnCode)
	}
}

func TestServer_WritesGoThroughCore(t *testing.T) {
	r := newRig(t, Config{Version: 1, Points: points}, true)
	c := r.dial(t)
	ctx := context.Background()
	eventually(t, "values taken", func() bool { return read(t, c, db1(0, 2)).Err() == nil })

	// A word and a REAL in one item: two writes, in order; core reads 99.5 back for temp, and that is what is held.
	r.core.mu.Lock()
	r.core.readBack["temp"] = 99.5
	r.core.mu.Unlock()
	data := []byte{0x00, 0x2A, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(data[2:], math.Float32bits(12.25))
	if err := c.WriteArea(ctx, db1(0, 6), data); err != nil {
		t.Fatalf("write DB1.DBB0..5: %v", err)
	}
	w := r.core.written()
	if len(w) != 2 || w[0]["tagId"] != "level" || w[0]["value"] != 42.0 || w[1]["tagId"] != "temp" || w[1]["value"] != 12.25 || !strings.HasPrefix(w[0]["client"].(string), "127.0.0.1") {
		t.Fatalf("core's writes = %v", w)
	}
	if got := math.Float32frombits(binary.BigEndian.Uint32(read(t, c, db1(2, 4)).Data)); got != 99.5 {
		t.Errorf("after the write DB1.DBD2 = %v, want core's read-back 99.5", got)
	}
	// One bit: the bool's tag only, the other bits of the byte kept.
	if err := c.WriteBit(ctx, model.BitAddress{Area: model.AreaMerkers, ByteOffset: 0, BitOffset: 2}, true); err != nil {
		t.Fatalf("write M0.2: %v", err)
	}
	if w := r.core.written(); w[len(w)-1]["tagId"] != "stop" || w[len(w)-1]["value"] != true {
		t.Errorf("bit write = %v", w[len(w)-1])
	}
	if b := read(t, c, model.Address{Area: model.AreaMerkers, Start: 0, Size: 1}).Data; b[0] != 0b0110 {
		t.Errorf("MB0 = %08b", b[0])
	}
}

func TestServer_RefusesWritesTheMapDoesNotHold(t *testing.T) {
	r := newRig(t, Config{Version: 1, Points: points}, true)
	c := r.dial(t)
	ctx := context.Background()
	eventually(t, "values taken", func() bool { return read(t, c, db1(0, 2)).Err() == nil })
	r.core.mu.Lock()
	r.core.refuse["speed"] = int(CodeHardwareFault)
	r.core.mu.Unlock()
	for name, tc := range map[string]struct {
		addr model.Address
		data []byte
		code byte
	}{
		"read-only point":        {db1(6, 10), make([]byte, 10), CodeAccess},
		"half a REAL":            {db1(2, 2), []byte{1, 2}, CodeInconsistent},
		"no tag there":           {db1(16, 2), []byte{1, 2}, wire.RetCodeAddressFault},
		"an input":               {model.Address{Area: model.AreaInputs, Start: 0, Size: 1}, []byte{0}, wire.RetCodeAccessFault},
		"a counter":              {model.Address{Area: model.AreaCounter, Start: 3, Size: 1}, []byte{0, 1}, wire.RetCodeAccessFault},
		"a byte of a few bits":   {model.Address{Area: model.AreaMerkers, Start: 0, Size: 1}, []byte{0xFF}, CodeAddress},
		"core refuses the value": {model.Address{Area: model.AreaOutputs, Start: 2, Size: 2}, []byte{0, 1}, CodeHardwareFault},
	} {
		if code := itemCode(c.WriteArea(ctx, tc.addr, tc.data)); code != tc.code {
			t.Errorf("%s: item code %#x, want %#x", name, code, tc.code)
		}
	}
	if got := binary.BigEndian.Uint16(read(t, c, model.Address{Area: model.AreaOutputs, Start: 2, Size: 2}).Data); got != 1500 {
		t.Errorf("a refused write changed QW2: %d", got)
	}
	if w := r.core.written(); len(w) != 1 || w[0]["tagId"] != "speed" {
		t.Errorf("core was asked %v (only the write it refused should reach it)", w)
	}
}

func TestServer_TakesANewMapAndReportsStatus(t *testing.T) {
	r := newRig(t, Config{Version: 1, Points: points[:2]}, true)
	c := r.dial(t)
	eventually(t, "values taken", func() bool { return read(t, c, db1(0, 2)).Err() == nil })
	if res := read(t, c, model.Address{Area: model.AreaDB, DBNumber: 5, Start: 0, Size: 2}); res.ReturnCode != wire.RetCodeNotAvailable {
		t.Errorf("DB5 before it is mapped: code %#x", res.ReturnCode)
	}
	// A new data block: the server is made again on the same port; its clients reconnect. "speed" was not mapped when its
	// value came: it is served from the value kept then.
	next := append(append([]Point(nil), points[:2]...), Point{TagID: "level", Address: "%DB5.DBD0", WireType: "int32", Path: "Tank/level", DataType: "int"},
		Point{TagID: "speed", Address: "%DB5.DBW4", WireType: "uint16", Path: "Pump/speed", DataType: "int"})
	r.core.setConfig(Config{Version: 2, Points: next})
	var c2 *client.Client
	eventually(t, "DB5 served", func() bool {
		if c2 == nil {
			c2 = client.New("127.0.0.1", client.WithPort(r.port), client.WithRackSlot(0, 1), client.WithTimeout(time.Second))
			if c2.Connect(context.Background()) != nil {
				c2 = nil
				return false
			}
		}
		res, err := c2.ReadArea(context.Background(), model.Address{Area: model.AreaDB, DBNumber: 5, Start: 0, Size: 4})
		if err != nil || (res.Err() != nil && res.ReturnCode == 0) { // the server it reached before it was made again
			_ = c2.Close()
			c2 = nil
			return false
		}
		return res.Err() == nil && binary.BigEndian.Uint32(res.Data) == 1234
	})
	if res, err := c2.ReadArea(context.Background(), model.Address{Area: model.AreaDB, DBNumber: 5, Start: 4, Size: 2}); err != nil || res.Err() != nil || binary.BigEndian.Uint16(res.Data) != 1500 {
		t.Errorf("a tag mapped after its value came: %v %+v", err, res)
	}
	defer c2.Close()
	eventually(t, "status reported with the client", func() bool {
		r.core.mu.Lock()
		defer r.core.mu.Unlock()
		n := len(r.core.status)
		return n > 0 && len(r.core.status[n-1].Clients) >= 1 && r.core.status[n-1].Requests > 0
	})
}

func TestServer_AllowlistRefusesOtherClients(t *testing.T) {
	r := newRig(t, Config{Version: 1, Allow: []string{"10.9.9.9"}, Points: points}, true)
	c := client.New("127.0.0.1", client.WithPort(r.port), client.WithRackSlot(0, 1), client.WithTimeout(time.Second))
	eventually(t, "listening and refusing", func() bool {
		err := c.Connect(context.Background())
		_ = c.Close()
		return err != nil && len(r.core.statusRefused()) > 0
	})
}

func (f *fakeCore) statusRefused() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for _, s := range f.status {
		if s.Refused > 0 {
			out = append(out, s.Refused)
		}
	}
	return out
}
