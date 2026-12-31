// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	gomodbus "github.com/otfabric/go-modbus"

	"github.com/mod-bee/modbee-fabric/protocols/modbus"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// fakeCore is core's write path as the server sees it: what was written, by whom; a refusal for one tag.
type fakeCore struct {
	mu     sync.Mutex
	writes []string
	refuse map[string]byte
	// pushed, when set, is given each written value as core's live values push it, before the write answers.
	pushed func(tagID string, v any)
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, client string) (*Value, byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ex := f.refuse[tagID]; ex != 0 {
		return nil, ex, errors.New("refused by the gateway")
	}
	f.writes = append(f.writes, fmt.Sprintf("%s=%v by %s", tagID, v, client))
	if f.pushed != nil {
		f.pushed(tagID, v)
	}
	return &Value{V: v, Q: 192}, 0, nil // the device read it back as written
}

func (f *fakeCore) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

var testMap = []Point{
	{TagID: "speed", Path: "Line 1/speed", DataType: "int", Table: HoldingReg, Address: 1, WireType: "int16", Writable: true},
	{TagID: "temp", Path: "Line 1/temp", DataType: "float", Table: HoldingReg, Address: 2, WireType: "float32", Writable: true},
	{TagID: "count", Path: "Line 1/count", DataType: "int", Table: HoldingReg, Address: 4, WireType: "int64", WordOrder: "little", Writable: true},
	{TagID: "total", Path: "Line 1/total", DataType: "int", Table: InputRegister, Address: 1, WireType: "uint32", WordOrder: "little"},
	{TagID: "run", Path: "Line 1/run", DataType: "bool", Table: Coil, Address: 1, WireType: "bool", Writable: true},
	{TagID: "fault", Path: "Line 1/fault", DataType: "bool", Table: DiscreteInput, Address: 1, WireType: "bool"},
	{TagID: "lost", Path: "Line 2/level", DataType: "float", Table: HoldingReg, Address: 100, WireType: "uint16"},
	{TagID: "ro", Path: "Line 1/limit", DataType: "int", Table: HoldingReg, Address: 11, WireType: "uint16"},
	{TagID: "big", Path: "Line 1/big", DataType: "int", Table: HoldingReg, Address: 12, WireType: "int16"},
}

func start(t *testing.T, core *fakeCore, cfg Config) (*Server, string) {
	t.Helper()
	s := New(core, t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	s.SetValues(map[string]Value{
		"speed": {-1200, 192}, "temp": {21.5, 192}, "count": {float64(int64(1) << 40), 192}, "total": {70000.0, 192},
		"run": {true, 192}, "fault": {false, 192}, "lost": {3.0, 522}, "ro": {9.0, 192}, "big": {40000.0, 192},
	})
	addr, err := s.Start("127.0.0.1:0", DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	// The server logs through t: the test ends only after its clients' goroutines have.
	t.Cleanup(s.Stop)
	return s, addr.String()
}

func item(id uint32, addr string, w pb.WireType, wordLittle bool) *pb.Item {
	it := &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
	if wordLittle {
		it.WordOrder = pb.ByteOrder_LITTLE
	}
	return it
}

// The gateway's own Modbus driver (go-modbus as the client) reads and writes the map over TCP: every table, each wire type
// in its word order; a write reaches core's write path named for the client.
func TestARealModbusClientReadsAndWritesTheMap(t *testing.T) {
	core := &fakeCore{}
	s, addr := start(t, core, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	host, port, _ := net.SplitHostPort(addr)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := modbus.TCP().Dial(ctx, fmt.Sprintf(`{"host":%q,"port":%s,"unitId":1,"timeoutMs":3000}`, host, port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	items := []*pb.Item{
		item(1, "holding-register:1", pb.WireType_INT16, false),
		item(2, "holding-register:2", pb.WireType_FLOAT32, false),
		item(3, "holding-register:4", pb.WireType_INT64, true),
		item(4, "input-register:1", pb.WireType_UINT32, true),
		item(5, "coil:1", pb.WireType_BOOL, false),
		item(6, "discrete-input:1", pb.WireType_BOOL, false),
		item(7, "holding-register:100", pb.WireType_UINT16, false), // not Good: answered 0x0B, read as bad
	}
	got, err := c.Read(ctx, items)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{-1200.0, 21.5, float64(int64(1) << 40), 70000.0, true, false}
	for i, w := range want {
		v, err := drv.FromValue(got[i])
		if n, ok := v.(int64); ok {
			v = float64(n)
		}
		if n, ok := v.(uint64); ok {
			v = float64(n)
		}
		if err != nil || got[i].GetQuality() != 192 || v != w {
			t.Errorf("%s: %v (quality %d, %v), want %v", items[i].Address, v, got[i].GetQuality(), err, w)
		}
	}
	if got[6].GetQuality() == 192 {
		t.Errorf("a tag that is not Good was read as Good")
	}

	st, err := c.Write(ctx, []*pb.WriteItem{
		{Item: items[0], Value: &pb.Value{V: &pb.Value_I{I: -5}}},
		{Item: items[1], Value: &pb.Value{V: &pb.Value_D{D: 3.25}}},
		{Item: items[2], Value: &pb.Value{V: &pb.Value_I{I: -7}}},
		{Item: items[4], Value: &pb.Value{V: &pb.Value_B{B: false}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range st {
		if !x.GetOk() {
			t.Errorf("write %d refused: %s", i, x.GetError())
		}
	}
	w := strings.Join(core.taken(), "; ")
	for _, e := range []string{"speed=-5 by 127.0.0.1", "temp=3.25 by 127.0.0.1", "count=-7 by 127.0.0.1", "run=false by 127.0.0.1"} {
		if !strings.Contains(w, e) {
			t.Errorf("core got %q, not %q", w, e)
		}
	}
	if v := s.Status(); len(v.Clients) != 1 || v.Clients[0].Address != "127.0.0.1" || v.RequestsPerMinute < 5 {
		t.Errorf("status %+v", v)
	}
}

// raw sends one request PDU on a fresh connection and returns the reply PDU.
func raw(t *testing.T, addr string, unit byte, pdu ...byte) []byte {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	f := make([]byte, 7, 7+len(pdu))
	binary.BigEndian.PutUint16(f, 0x1234)
	binary.BigEndian.PutUint16(f[4:], uint16(1+len(pdu)))
	f[6] = unit
	if _, err := c.Write(append(f, pdu...)); err != nil {
		t.Fatal(err)
	}
	h := make([]byte, 7)
	if _, err := io.ReadFull(c, h); err != nil {
		t.Fatalf("no reply to % X: %v", pdu, err)
	}
	if binary.BigEndian.Uint16(h) != 0x1234 || h[6] != unit {
		t.Fatalf("reply header % X", h)
	}
	body := make([]byte, int(binary.BigEndian.Uint16(h[4:]))-1)
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatal(err)
	}
	return body
}

// The exceptions a client gets, each for its reason, and function 23 (write, then read).
func TestExceptionsAndReadWriteMultiple(t *testing.T) {
	core := &fakeCore{refuse: map[string]byte{"ro": 0}}
	_, addr := start(t, core, Config{Version: 1, UnitIDs: []int{1, 2}, Points: testMap})
	f32 := math.Float32bits(21.5)
	cases := []struct {
		name string
		unit byte
		pdu  []byte
		want []byte
	}{
		{"read holding 1..3 (int16, float32)", 1, []byte{3, 0, 0, 0, 3}, []byte{3, 6, 0xFB, 0x50, byte(f32 >> 24), byte(f32 >> 16), byte(f32 >> 8), byte(f32)}},
		{"a second unit id answers the same map", 2, []byte{3, 0, 0, 0, 1}, []byte{3, 2, 0xFB, 0x50}},
		{"an address no point covers", 1, []byte{3, 0, 200, 0, 1}, []byte{0x83, ExIllegalAddress}},
		{"a block over a gap reads the gap as 0", 1, []byte{3, 0, 7, 0, 4}, []byte{3, 8, 0, 0, 0, 0, 0, 0, 0, 9}},
		{"a block with no point in it", 1, []byte{3, 0, 20, 0, 5}, []byte{0x83, ExIllegalAddress}},
		{"a tag that is not Good", 1, []byte{3, 0, 99, 0, 1}, []byte{0x83, ExTargetFailed}},
		{"a value that does not fit its wire type", 1, []byte{3, 0, 11, 0, 1}, []byte{0x83, ExDeviceFailure}},
		{"a unit id it does not answer", 9, []byte{3, 0, 0, 0, 1}, []byte{0x83, ExPathUnavailable}},
		{"too many registers", 1, []byte{3, 0, 0, 0, 126}, []byte{0x83, ExIllegalValue}},
		{"a function the server does not serve (a vendor's 65)", 1, []byte{0x41}, []byte{0xC1, ExIllegalFunction}},
		{"a function nobody knows", 1, []byte{0x41, 0, 0}, []byte{0xC1, ExIllegalFunction}},
		{"a read-only point", 1, []byte{6, 0, 10, 0, 1}, []byte{0x86, ExIllegalAddress}},
		{"half of a float32", 1, []byte{0x10, 0, 2, 0, 1, 2, 0, 0}, []byte{0x90, ExIllegalAddress}},
		{"a coil value that is not on or off", 1, []byte{5, 0, 0, 0x12, 0x34}, []byte{0x85, ExIllegalValue}},
		{"a byte count that does not match", 1, []byte{0x10, 0, 0, 0, 1, 4, 0, 1, 0, 2}, []byte{0x90, ExIllegalValue}},
		{"coils 1..1 read", 1, []byte{1, 0, 0, 0, 1}, []byte{1, 1, 1}},
		{"discrete inputs read", 1, []byte{2, 0, 0, 0, 1}, []byte{2, 1, 0}},
		{"input registers, words little", 1, []byte{4, 0, 0, 0, 2}, []byte{4, 4, 0x11, 0x70, 0x00, 0x01}},
		// Function 23 writes before it reads (the Modbus spec): the read answers the value just written, as the device
		// read it back — not the one held before.
		{"write, then read (23)", 1, []byte{0x17, 0, 0, 0, 1, 0, 0, 0, 1, 2, 0, 7}, []byte{0x17, 2, 0, 7}},
	}
	for _, c := range cases {
		if got := raw(t, addr, c.unit, c.pdu...); string(got) != string(c.want) {
			t.Errorf("%s: % X, want % X", c.name, got, c.want)
		}
	}
	if w := strings.Join(core.taken(), "; "); w != "speed=7 by 127.0.0.1" {
		t.Errorf("writes %q", w)
	}
}

func TestARefusedWriteAnswersItsException(t *testing.T) {
	core := &fakeCore{refuse: map[string]byte{"speed": ExIllegalValue, "run": ExTargetFailed}}
	_, addr := start(t, core, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	if got := raw(t, addr, 1, 6, 0, 0, 0, 1); string(got) != string([]byte{0x86, ExIllegalValue}) {
		t.Errorf("refused register write: % X", got)
	}
	if got := raw(t, addr, 1, 5, 0, 0, 0xFF, 0); string(got) != string([]byte{0x85, ExTargetFailed}) {
		t.Errorf("refused coil write: % X", got)
	}
	if got := raw(t, addr, 1, 0x0F, 0, 0, 0, 1, 1, 1); string(got) != string([]byte{0x8F, ExTargetFailed}) {
		t.Errorf("refused coils write: % X", got)
	}
}

func TestAClientNotOnTheAllowlistIsRefused(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Allow: []string{"10.0.0.0/8", "192.168.1.5"}, Points: testMap})
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write([]byte{0, 1, 0, 0, 0, 6, 1, 3, 0, 0, 0, 1})
	if n, err := c.Read(make([]byte, 16)); err == nil {
		t.Fatalf("a client not on the allowlist got %d bytes", n)
	}
	// The refusal is counted as the connection is closed (go-modbus reports it just after).
	refused := func() bool {
		v := s.Status()
		return v.Refused == 1 && v.LastError != nil && strings.Contains(v.LastError.Message, "allowlist")
	}
	for end := time.Now().Add(2 * time.Second); !refused() && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	if !refused() {
		t.Errorf("status %+v", s.Status())
	}
	// On the list (a network that holds it): answered.
	if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, Allow: []string{"127.0.0.0/8"}, Points: testMap}); err != nil {
		t.Fatal(err)
	}
	if got := raw(t, addr, 1, 3, 0, 0, 0, 1); string(got) != string([]byte{3, 2, 0xFB, 0x50}) {
		t.Errorf("allowed: % X", got)
	}
}

func TestCoreSilentMeansNothingIsLive(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	s.SetStale()
	if got := raw(t, addr, 1, 3, 0, 0, 0, 1); string(got) != string([]byte{0x83, ExTargetFailed}) {
		t.Errorf("stale: % X", got)
	}
}

func TestAMapThatDoesNotHoldIsRefused(t *testing.T) {
	bad := []struct {
		p    []Point
		want string
	}{
		{[]Point{{Path: "a", Table: HoldingReg, Address: 1, WireType: "float32"}, {Path: "b", Table: HoldingReg, Address: 2, WireType: "int16"}}, "overlap"},
		{[]Point{{Path: "a", Table: Coil, Address: 1, WireType: "int16"}}, "one bit"},
		{[]Point{{Path: "a", Table: InputRegister, Address: 1, WireType: "int16", Writable: true}}, "read-only"},
		{[]Point{{Path: "a", Table: HoldingReg, Address: 65536, WireType: "float32"}}, "out of"},
		{[]Point{{Path: "a", Table: "memory", Address: 1, WireType: "int16"}}, "not a Modbus table"},
		{[]Point{{Path: "a", Table: HoldingReg, Address: 1, WireType: "string"}}, "wire type"},
	}
	for _, b := range bad {
		if _, err := compile(Config{Points: b.p}); err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("%+v: %v, want %q", b.p, err, b.want)
		}
	}
	if _, err := compile(Config{Allow: []string{"not-an-ip"}}); err == nil {
		t.Error("an allowlist entry that is not an address was taken")
	}
}

// A client that writes and then reads at once gets what the device read back — not the value the server held before
// the write, which it would otherwise answer until core's next refresh.
func TestAReadRightAfterAWriteAnswersTheReadBack(t *testing.T) {
	_, addr := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	if got := raw(t, addr, 1, 6, 0, 0, 0, 77); string(got) != string([]byte{6, 0, 0, 0, 77}) {
		t.Fatalf("write: % X", got)
	}
	if got := raw(t, addr, 1, 3, 0, 0, 0, 1); string(got) != string([]byte{3, 2, 0, 77}) {
		t.Errorf("read right after the write: % X, want 03 02 00 4D", got)
	}
}

// The functions beyond the tables, as go-modbus's client asks them: device identification (43/14) and the server id
// (17) from the identity core gives, diagnostics (8) with its counters and their clearing, exception status (7), the
// comm event counter and log (11, 12), and a mask write (22) through the write path; then a client's connection ended
// by the id its status shows.
func TestFunctionsBeyondTheTablesAndEndingAConnection(t *testing.T) {
	core := &fakeCore{}
	id := Identity{VendorName: "ModBee", ProductCode: "MGW", Revision: "1.2", ProductName: "Edge Gateway", ModelName: "Line 1"}
	s, addr := start(t, core, Config{Version: 1, UnitIDs: []int{1}, Points: testMap, Identity: id})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := gomodbus.New(gomodbus.NewConfig(gomodbus.TransportConfig{URL: "tcp://" + addr}, gomodbus.ExecutionConfig{}, gomodbus.ObservabilityConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.OpenContext(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	di, err := c.ReadDeviceIdentification(ctx, 1, gomodbus.DeviceIDRegular, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[gomodbus.DeviceIDObjectID]string{}
	for _, o := range di.Objects {
		got[o.ID] = o.Value
	}
	if got[0] != "ModBee" || got[1] != "MGW" || got[2] != "1.2" || got[4] != "Edge Gateway" || got[5] != "Line 1" {
		t.Fatalf("identification %v", got)
	}
	if rs, err := c.ReportServerID(ctx, 1); err != nil || string(rs.Data) != "Edge Gateway\xff" {
		t.Fatalf("server id %v %v", rs, err)
	}
	if d, err := c.Diagnostics(ctx, 1, gomodbus.DiagReturnQueryData, []byte{0xA5, 0x37}); err != nil || string(d.Data) != "\xa5\x37" {
		t.Fatalf("query data %v %v", d, err)
	}
	if d, err := c.Diagnostics(ctx, 1, gomodbus.DiagReturnBusMessageCount, []byte{0, 0}); err != nil || binary.BigEndian.Uint16(d.Data) < 4 {
		t.Fatalf("bus messages %v %v", d, err)
	}
	if _, err := c.Diagnostics(ctx, 1, gomodbus.DiagClearCountersAndDiagnosticReg, []byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	if d, err := c.Diagnostics(ctx, 1, gomodbus.DiagReturnServerMessageCount, []byte{0, 0}); err != nil || binary.BigEndian.Uint16(d.Data) != 1 {
		t.Fatalf("server messages after clearing %v %v", d, err)
	}
	if _, err := c.Diagnostics(ctx, 1, gomodbus.DiagForceListenOnlyMode, []byte{0, 0}); !errors.Is(err, gomodbus.ErrIllegalFunction) {
		t.Fatalf("listen only %v", err)
	}
	if st, err := c.ReadExceptionStatus(ctx, 1); err != nil || st != 0 {
		t.Fatalf("exception status %d %v", st, err)
	}
	if ec, err := c.GetCommEventCounter(ctx, 1); err != nil || ec.EventCount == 0 {
		t.Fatalf("event counter %+v %v", ec, err)
	}
	if el, err := c.GetCommEventLog(ctx, 1); err != nil || el.MessageCount == 0 {
		t.Fatalf("event log %+v %v", el, err)
	}
	// speed is -1200 (0xFB50): AND 0x00FF, OR 0x0A00 → 0x0A50 = 2640.
	if err := c.MaskWriteRegister(ctx, 1, 0, 0x00FF, 0x0A00); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || !strings.HasPrefix(w[0], "speed=2640 by ") {
		t.Fatalf("writes %v", w)
	}
	if err := c.MaskWriteRegister(ctx, 1, 10, 0, 1); !errors.Is(err, gomodbus.ErrIllegalDataAddress) {
		t.Fatalf("a read-only register masked: %v", err)
	}
	if _, err := c.ReportServerID(ctx, 9); !errors.Is(err, gomodbus.ErrGWPathUnavailable) {
		t.Fatalf("another unit %v", err)
	}
	var cid string
	for end := time.Now().Add(3 * time.Second); cid == "" && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cl := s.Status().Clients; len(cl) == 1 {
			cid = cl[0].ID
		}
	}
	args := []byte(`{"id":` + cid + `}`)
	if _, err := s.Command(ctx, northbound.Command{Kind: "disconnect", Args: args}); err != nil {
		t.Fatalf("disconnect %q: %v", cid, err)
	}
	if _, err := c.ReadExceptionStatus(ctx, 1); err == nil {
		t.Fatal("the ended connection still answers")
	}
	// The connection ends as its goroutine returns: until then it is still being closed.
	_, err = s.Command(ctx, northbound.Command{Kind: "disconnect", Args: args})
	for end := time.Now().Add(3 * time.Second); err == nil && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		_, err = s.Command(ctx, northbound.Command{Kind: "disconnect", Args: args})
	}
	if !errors.Is(err, northbound.ErrNotFound) || len(s.Status().Clients) > 0 {
		t.Fatalf("ended twice: %v, %v", err, s.Status().Clients)
	}
}

// A client connected before the allowlist leaves it out is ended when the new allowlist is taken.
func TestAConnectionTheNewAllowlistLeavesOutIsEnded(t *testing.T) {
	s, addr := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte{0, 1, 0, 0, 0, 6, 1, 3, 0, 0, 0, 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 16)); err != nil {
		t.Fatalf("a client on the allowlist is answered: %v", err)
	}
	if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, Allow: []string{"10.0.0.0/8"}, Points: testMap}); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte{0, 2, 0, 0, 0, 6, 1, 3, 0, 0, 0, 1})
	if n, err := c.Read(make([]byte, 16)); err == nil {
		t.Fatalf("a client the allowlist left out got %d bytes", n)
	}
}
