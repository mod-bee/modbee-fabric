// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func dialTo(t testing.TB, p *Protocol, cfg map[string]any) drv.Conn {
	t.Helper()
	js, _ := json.Marshal(cfg)
	c, err := p.Dial(context.Background(), string(js))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func hostPort(addr string) map[string]any {
	h, p, _ := strings.Cut(addr, ":")
	var port int
	_ = json.Unmarshal([]byte(p), &port)
	return map[string]any{"host": h, "port": port, "unitId": 1, "timeoutMs": 2000}
}

func with(cfg map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range cfg {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func readAll(t *testing.T, c drv.Conn, items ...*pb.Item) []any {
	t.Helper()
	vals, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]any, len(vals))
	for i, v := range vals {
		if v.GetQuality() != drv.QualityGood {
			out[i] = "bad"
			continue
		}
		out[i], _ = drv.FromValue(v)
	}
	return out
}

func writeOne(t *testing.T, c drv.Conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	res, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return res[0]
}

func withCodec(it *pb.Item, id string) *pb.Item {
	it.OptionsJson = `{"codec":"` + id + `"}`
	return it
}

// The batch planner reads neighbours in one request per unit and table, within the connection's merge gap, request
// size and block boundaries; a point of another unit goes to that unit.
func TestNeighboursAreReadAsOneRequest(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	c := dialTo(t, TCP(), hostPort(addr))
	items := []*pb.Item{
		item(1, "holding-register:1", pb.WireType_UINT16),
		item(2, "holding-register:10", pb.WireType_FLOAT32), // gap 8 after 1: one request 1..11
		item(3, "holding-register:30", pb.WireType_UINT16),  // gap 18: its own
		item(4, "coil:5", pb.WireType_BOOL),
		item(5, "coil:6", pb.WireType_BOOL),
		item(6, "nonsense", pb.WireType_UINT16),
		item(7, "2.holding-register:1", pb.WireType_UINT16), // unit 2
		item(8, "9.40001", pb.WireType_UINT16),              // unit 9: the gateway gets no answer
	}
	got := readAll(t, c, items...)
	if got[5] != "bad" || got[7] != "bad" || got[0] == "bad" || got[6] == "bad" {
		t.Fatalf("values %v", got)
	}
	want := []string{"u1 fc1 4+2", "u1 fc3 0+11", "u1 fc3 29+1", "u2 fc3 0+1", "u9 fc3 0+1"}
	if r := d.requests(); !sameSet(r, want) {
		t.Fatalf("requests %v, want %v", r, want)
	}

	c = dialTo(t, TCP(), with(hostPort(addr), "maxRegisters", 4, "maxGap", 0, "boundaries", "holding-register:3"))
	readAll(t, c, item(1, "holding-register:1", pb.WireType_UINT16), item(2, "holding-register:2", pb.WireType_UINT16),
		item(3, "holding-register:3", pb.WireType_UINT32), item(4, "holding-register:5", pb.WireType_UINT64))
	if r := d.requests(); !sameSet(r, []string{"u1 fc3 0+2", "u1 fc3 2+2", "u1 fc3 4+4"}) {
		t.Fatalf("with 4 registers a request and a boundary at 3: %v", r)
	}
	// A point across a boundary cannot be read in one piece: it alone is bad.
	if v := readAll(t, c, item(1, "holding-register:2", pb.WireType_UINT32), item(2, "holding-register:5", pb.WireType_UINT16)); v[0] != "bad" || v[1] == "bad" {
		t.Fatalf("across the boundary: %v", v)
	}
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, s := range a {
		m[s]++
	}
	for _, s := range b {
		m[s]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}

// Every function go-modbus offers a client, as points: the FIFO queue, file records, identification, exception status,
// diagnostics, the event counter and log, the server id.
func TestTheDevicesOtherFunctions(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	d.diagReg = 0x0102
	c := dialTo(t, TCP(), hostPort(addr))
	fifo := item(1, "fifo-queue:100", pb.WireType_UINT16)
	fifo.Count = 31
	bit := item(4, "exception-status", pb.WireType_BOOL)
	bit.BitIndex = 2
	got := readAll(t, c, fifo, item(2, "device-id:vendor-name", pb.WireType_STRING), item(3, "device-id:128", pb.WireType_STRING),
		bit, item(5, "exception-status", pb.WireType_UINT8), item(6, "diagnostic:register", pb.WireType_UINT16),
		item(7, "diagnostic:bus-messages", pb.WireType_UINT16), item(8, "diagnostic:loopback", pb.WireType_BOOL),
		item(9, "comm-event:count", pb.WireType_UINT16), item(10, "comm-event:status", pb.WireType_UINT16),
		item(11, "comm-event:messages", pb.WireType_UINT16), item(12, "comm-event:log", pb.WireType_JSON),
		item(13, "server-id", pb.WireType_STRING), item(14, "server-id:6", pb.WireType_BOOL), item(15, "fifo-queue:7", pb.WireType_UINT16),
		item(16, "device-id:vendor-url", pb.WireType_STRING), item(17, "diagnostic:clear-counters", pb.WireType_BOOL),
		item(18, "server-id:5", pb.WireType_BOOL), item(19, "server-id:6", pb.WireType_JSON), item(20, "server-id", pb.WireType_JSON))
	want := []any{
		[]any{float64(7), float64(8), float64(9)}, "ModBee", "serial 42", true, uint64(0xA5), uint64(0x0102), uint64(0x0B), true,
		uint64(12), uint64(0xFFFF), uint64(30),
		map[string]any{"status": float64(0), "eventCount": float64(12), "messageCount": float64(30), "events": []any{float64(0x20), float64(0)}},
		// The device's id is "PUMP-7", its run indicator OFF, one byte of additional data after it (which a guess from
		// the last byte would take for ON); the byte after five bytes is neither OFF nor ON.
		"PUMP-7", false, "bad", "bad", "bad", "bad",
		map[string]any{"data": "50554d502d3700ff", "text": "PUMP-7", "id": "50554d502d37", "idText": "PUMP-7", "additional": "ff", "running": false},
		map[string]any{"data": "50554d502d3700ff", "text": "PUMP-7"},
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("point %d: %#v, want %#v", i+1, got[i], want[i])
		}
	}
	// The objects share one identification request, the counter and status one Get Comm Event Counter.
	n := map[string]int{}
	for _, r := range d.requests() {
		n[strings.Fields(r)[1]]++
	}
	if n["fc43"] != 1 || n["fc11"] != 1 || n["fc12"] != 1 || n["fc17"] != 1 || n["fc7"] != 1 {
		t.Errorf("requests per function: %v", n)
	}

	// File records: written and read back, several points in one request.
	f1 := item(20, "file-record:4:10", pb.WireType_FLOAT32)
	f2 := item(21, "file-record:4:12", pb.WireType_STRING)
	f2.StringLength = 6
	if st := writeOne(t, c, f1, 2.5); !st.GetOk() {
		t.Fatal(st.GetError())
	}
	if st := writeOne(t, c, f2, "abc"); !st.GetOk() {
		t.Fatal(st.GetError())
	}
	d.requests()
	if v := readAll(t, c, f1, f2); v[0] != 2.5 || v[1] != "abc" {
		t.Fatalf("file records %v", v)
	}
	if r := d.requests(); len(r) != 1 || r[0] != "u1 fc20 2 sub-requests" {
		t.Fatalf("file record reads %v", r)
	}

	// Diagnostic commands are written; reading one is bad, writing a read-only value is refused.
	for _, w := range []struct {
		addr string
		wt   pb.WireType
		v    any
		want string
	}{
		{"diagnostic:clear-counters", pb.WireType_BOOL, true, "sub 10"},
		{"diagnostic:clear-overrun-counter", pb.WireType_BOOL, true, "sub 20"},
		{"diagnostic:restart-communications", pb.WireType_BOOL, true, "sub 1 data ff 00"},
		{"diagnostic:restart-communications", pb.WireType_BOOL, false, "sub 1 data 00 00"},
		{"diagnostic:ascii-delimiter", pb.WireType_UINT8, float64('\r'), "sub 3 data 0d 00"},
		{"diagnostic:force-listen-only", pb.WireType_BOOL, true, "sub 4"},
	} {
		if st := writeOne(t, c, item(30, w.addr, w.wt), w.v); !st.GetOk() {
			t.Fatalf("%s: %s", w.addr, st.GetError())
		}
		if r := d.requests(); len(r) != 1 || !strings.Contains(r[0], w.want) {
			t.Errorf("%s = %v: %v", w.addr, w.v, r)
		}
	}
	if d.cleared != 2 || !d.listen {
		t.Errorf("commands: cleared %d, listen-only %v", d.cleared, d.listen)
	}
	if st := writeOne(t, c, item(31, "diagnostic:clear-counters", pb.WireType_BOOL), false); st.GetOk() {
		t.Error("a command written false ran")
	}
	if st := writeOne(t, c, item(32, "diagnostic:register", pb.WireType_UINT16), 1.0); st.GetOk() {
		t.Error("a counter was written")
	}
}

// The write functions a connection chooses: single or multiple for coils and registers, read/write (23) with its
// read-back, mask write (22) for a register's bit.
func TestWriteFunctions(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	bit := item(3, "holding-register:20", pb.WireType_BOOL)
	bit.BitIndex = 4
	for _, c := range []struct {
		cfg  []any
		it   *pb.Item
		v    any
		want []string
	}{
		{nil, item(1, "coil:3", pb.WireType_BOOL), true, []string{"u1 fc5 2+1"}},
		{[]any{"coilWrite", "multiple"}, item(1, "coil:3", pb.WireType_BOOL), true, []string{"u1 fc15 2+1"}},
		{nil, item(2, "holding-register:10", pb.WireType_UINT16), 7.0, []string{"u1 fc6 9+1"}},
		{nil, item(2, "holding-register:10", pb.WireType_UINT32), 7.0, []string{"u1 fc16 9+2"}},
		{[]any{"registerWrite", "multiple"}, item(2, "holding-register:10", pb.WireType_UINT16), 7.0, []string{"u1 fc16 9+1"}},
		{[]any{"registerWrite", "read-write"}, item(2, "holding-register:10", pb.WireType_UINT32), 7.0, []string{"u1 fc23 w9+2 r9+2"}},
		{nil, bit, true, []string{"u1 fc22 19 &ffef |0010"}},
		{[]any{"bitWrite", "read-modify-write"}, bit, true, []string{"u1 fc3 19+1", "u1 fc6 19+1"}},
		{[]any{"bitWrite", "mask"}, bit, false, []string{"u1 fc22 19 &ffef |0000"}},
		{nil, item(4, "3.holding-register:1", pb.WireType_UINT16), 9.0, []string{"u3 fc6 0+1"}},
	} {
		conn := dialTo(t, TCP(), with(hostPort(addr), c.cfg...))
		if st := writeOne(t, conn, c.it, c.v); !st.GetOk() {
			t.Fatalf("%v %s: %s (%v)", c.cfg, c.it.GetAddress(), st.GetError(), d.requests())
		}
		if r := d.requests(); !reflect.DeepEqual(r, c.want) {
			t.Errorf("%v %s: %v, want %v", c.cfg, c.it.GetAddress(), r, c.want)
		}
	}
	if d.holding[19] != 0 || d.holding[9] != 0 || d.holding[10] != 7 {
		t.Errorf("registers %v", d.holding[9:20])
	}
	// A read-only connection reads, and refuses every write before it reaches the device.
	ro := dialTo(t, TCP(), with(hostPort(addr), "readOnly", true))
	if st := writeOne(t, ro, item(1, "coil:3", pb.WireType_BOOL), false); st.GetOk() {
		t.Error("a read-only connection wrote")
	}
	if v := readAll(t, ro, item(1, "coil:3", pb.WireType_BOOL)); v[0] != true {
		t.Errorf("a read-only connection reads %v", v)
	}
	if r := d.requests(); !reflect.DeepEqual(r, []string{"u1 fc1 2+1"}) {
		t.Errorf("read-only: %v", r)
	}
}

// go-modbus's codecs: values a wire type and byte order do not describe.
func TestCodecs(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	c := dialTo(t, TCP(), hostPort(addr))
	for _, k := range []struct {
		it   *pb.Item
		v    any
		regs []uint16
	}{
		{withCodec(item(1, "holding-register:100", pb.WireType_INT32), "int32_m10k/order:high_to_low"), int64(12345678), []uint16{1234, 5678}},
		{withCodec(item(2, "holding-register:110", pb.WireType_STRING), "packed_bcd/registers:2"), "12345678", []uint16{0x1234, 0x5678}},
		{withCodec(item(8, "holding-register:115", pb.WireType_STRING), "bcd/registers:2"), "1234", []uint16{0x0102, 0x0304}},
		{withCodec(item(3, "holding-register:120", pb.WireType_STRING), "ip_addr"), "10.0.0.7", []uint16{0x0A00, 0x0007}},
		{withCodec(item(4, "holding-register:130", pb.WireType_STRING), "eui48"), "00:1b:63:84:45:e6", []uint16{0x001B, 0x6384, 0x45E6}},
		{withCodec(item(5, "holding-register:140", pb.WireType_INT64), "int48/layout:123456"), int64(-2), nil},
		{withCodec(item(6, "file-record:1:0", pb.WireType_UINT64), "uint64_m10k/order:low_to_high"), uint64(1_0002_0003), []uint16{3, 2, 1, 0}},
	} {
		if st := writeOne(t, c, k.it, k.v); !st.GetOk() {
			t.Fatalf("%s: %s", k.it.GetOptionsJson(), st.GetError())
		}
		got := readAll(t, c, k.it)
		want := k.v
		if i, ok := want.(int64); ok {
			want = i
		}
		if !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: read %#v, wrote %#v", k.it.GetOptionsJson(), got[0], k.v)
		}
		if a, _ := ParseAddress(k.it.GetAddress()); a.Table == HoldingReg && k.regs != nil {
			if regs := d.holding[a.Number-1 : a.Number-1+len(k.regs)]; !reflect.DeepEqual(regs, k.regs) {
				t.Errorf("%s: registers %04x, want %04x", k.it.GetOptionsJson(), regs, k.regs)
			}
		}
	}
	tm := withCodec(item(7, "holding-register:200", pb.WireType_DATETIME), "datetime_iec870_utc")
	if st := writeOne(t, c, tm, "2026-11-19T10:20:30.5Z"); !st.GetOk() {
		t.Fatal(st.GetError())
	}
	if v := readAll(t, c, tm); v[0] != "2026-11-19T10:20:30.5Z" {
		t.Errorf("CP56Time2a: %v", v[0])
	}
	for _, bad := range []*pb.Item{
		withCodec(item(1, "holding-register:1", pb.WireType_UINT16), "int32_m10k/order:high_to_low"),
		withCodec(item(1, "coil:1", pb.WireType_BOOL), "uint16/layout:12"),
		withCodec(item(1, "holding-register:1", pb.WireType_UINT16), "no-such-codec"),
	} {
		if _, err := TCP().Validate(bad); err == nil {
			t.Errorf("%s %s %s accepted", bad.GetAddress(), bad.GetWireType(), bad.GetOptionsJson())
		}
	}
}

// Browse lists the identification objects and the serial-line values the device answers; Discover finds the units
// behind a gateway.
func TestBrowseAndDiscover(t *testing.T) {
	_, addr := serve(t, "tcp", nil, nil)
	c := dialTo(t, TCP(), hostPort(addr))
	var nodes []string
	err := c.(drv.Browser).Browse(context.Background(), &pb.BrowseRequest{Depth: 2}, func(n *pb.BrowseNode) error {
		nodes = append(nodes, n.GetAddress())
		if n.GetAddress() != "device-id" && n.GetAddress() != "diagnostics" {
			if _, err := ParseAddress(n.GetAddress()); err != nil {
				t.Errorf("browse lists %s: %v", n.GetAddress(), err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"device-id", "device-id:vendor-name", "device-id:product-name", "device-id:128", "diagnostics",
		"exception-status", "diagnostic:bus-messages", "diagnostic:clear-counters", "comm-event:count", "comm-event:log", "server-id"} {
		if !strings.Contains(" "+strings.Join(nodes, " ")+" ", " "+want+" ") {
			t.Errorf("browse lacks %s: %v", want, nodes)
		}
	}
	var found []string
	cfg, _ := json.Marshal(with(hostPort(addr), "unitFrom", 1, "unitTo", 5, "timeoutMs", 300))
	err = TCP().Discover(context.Background(), &pb.DiscoverRequest{Type: "modbus-tcp", ConfigJson: string(cfg)}, func(d *pb.DiscoveredDevice) error {
		var c map[string]any
		_ = json.Unmarshal([]byte(d.GetConfigJson()), &c)
		if c["host"] == nil || c["unitFrom"] != nil {
			t.Errorf("found as %s", d.GetConfigJson())
		}
		found = append(found, d.GetName())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(found, []string{"ModBee SIM-1 v1.2 (unit 1)", "ModBee SIM-1 v1.2 (unit 2)", "ModBee SIM-1 v1.2 (unit 3)"}) {
		t.Fatalf("found %v", found)
	}
}

// Test names the device by its identification.
func TestIdentity(t *testing.T) {
	_, addr := serve(t, "tcp", nil, nil)
	id, err := dialTo(t, TCP(), hostPort(addr)).Identity(context.Background())
	if err != nil || id != "Modbus unit 1 answered: ModBee SIM-1 v1.2" {
		t.Fatalf("%q, %v", id, err)
	}
	id, err = dialTo(t, TCP(), with(hostPort(addr), "pingAddress", "diagnostic:loopback")).Identity(context.Background())
	if err != nil || !strings.HasPrefix(id, "Modbus unit 1 answered") || strings.Contains(id, "refused") {
		t.Fatalf("loopback as the health check: %q, %v", id, err)
	}
}

// A TCP connection may hold several connections to the device: reads at the same time each take their own.
func TestAConnectionPool(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	c := dialTo(t, TCP(), with(hostPort(addr), "connections", 3))
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			readAll(t, c, item(1, "holding-register:1", pb.WireType_UINT16))
		}()
	}
	wg.Wait()
	d.mu.Lock()
	n := d.conns
	d.mu.Unlock()
	if n < 2 || n > 3 {
		t.Fatalf("%d connections to the device", n)
	}
}

// A request a device leaves unanswered is sent again, as often as the connection says; an exception is an answer
// and is not.
func TestRetries(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	pt := item(1, "holding-register:1", pb.WireType_UINT16)
	d.stall = 1
	if _, err := dialTo(t, TCP(), with(hostPort(addr), "timeoutMs", 300)).Read(context.Background(), []*pb.Item{pt}); err == nil {
		t.Fatal("an unanswered request without retries")
	}
	d.requests()
	d.stall = 2
	c := dialTo(t, TCP(), with(hostPort(addr), "retries", 2, "timeoutMs", 300))
	if v := readAll(t, c, pt); v[0] == "bad" {
		t.Fatal("read after two retries")
	}
	if r := d.requests(); len(r) != 3 {
		t.Fatalf("requests %v", r)
	}
	readAll(t, c, item(1, "9.holding-register:1", pb.WireType_UINT16))
	if r := d.requests(); len(r) != 1 {
		t.Fatalf("an exception was retried: %v", r)
	}
}

// Over UDP nothing fails on its own: a device that does not answer the health check is not dialled.
func TestAQuietUDPDeviceIsDown(t *testing.T) {
	for _, p := range []*Protocol{TCP(), RTU()} {
		_, err := p.Dial(context.Background(), `{"transport":"udp","host":"127.0.0.1","port":1,"timeoutMs":300}`)
		if err == nil || !strings.Contains(err.Error(), "no answer over UDP") {
			t.Errorf("%s: %v", p.typ, err)
		}
	}
}
