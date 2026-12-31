// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"
	"github.com/otfabric/go-canbus/virtual"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

func item(id uint32, address string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: w, BitIndex: -1}
}

func TestAPointIsAFrameAMessageASignalOrTheBus(t *testing.T) {
	frame := func(id uint32, ext bool, offset int, whole bool) point {
		return point{kind: kindFrame, src: source{k: key{id: id, ext: ext}}, offset: offset, whole: whole, wire: pb.WireType_UINT16, count: 1, little: true}
	}
	for in, want := range map[string]point{
		"0x123:2":             frame(0x123, false, 2, false),
		" 0x18fef100:6":       frame(0x18FEF100, true, 6, false),
		"0X1FFFFFFF":          frame(0x1FFFFFFF, true, 0, true),
		"0x0:0":               frame(0, false, 0, false),
		"0x00000123:4":        frame(0x123, true, 4, false),
		"0x1FFFF":             frame(0x1FFFF, true, 0, true),
		"0x123:62":            frame(0x123, false, 62, false),
		"xl:0x7FF@5:2046":     {kind: kindXL, src: source{k: key{id: 0x7FF, xl: true, vcid: 5}}, offset: 2046, wire: pb.WireType_UINT16, count: 1, little: true},
		"xl:0x20":             {kind: kindXL, src: source{k: key{id: 0x20, xl: true}}, whole: true, wire: pb.WireType_UINT16, count: 1, little: true},
		"isotp:0x7E0/0x7E8:4": {kind: kindISOTP, src: source{tp: tpKey{tx: 0x7E0, rx: 0x7E8}, isTP: true}, offset: 4, wire: pb.WireType_UINT16, count: 1, little: true},
		"isotp:0x18DA10F1/0x18DAF110": {kind: kindISOTP, src: source{tp: tpKey{tx: 0x18DA10F1, rx: 0x18DAF110, ext: true}, isTP: true}, whole: true,
			wire: pb.WireType_UINT16, count: 1, little: true},
		"isotp-ext:0x6F1.12/0x612.f1:4093": {kind: kindISOTP, src: source{tp: tpKey{tx: 0x6F1, rx: 0x612, mode: isotp.Extended, txAddr: 0x12, rxAddr: 0xF1}, isTP: true},
			offset: 4093, wire: pb.WireType_UINT16, count: 1, little: true},
		"isotp-mix:0x18CEF1A0.33/0x18CEA0F1.33": {kind: kindISOTP, src: source{tp: tpKey{tx: 0x18CEF1A0, rx: 0x18CEA0F1, ext: true, mode: isotp.Mixed, txAddr: 0x33, rxAddr: 0x33}, isTP: true},
			whole: true, wire: pb.WireType_UINT16, count: 1, little: true},
		"Engine.Speed": {kind: kindSignal, message: "Engine", signal: "Speed", wire: pb.WireType_UINT16, count: 1, little: true},
		"bus:rxErrors": {kind: kindBus, status: "rxErrors", wire: pb.WireType_UINT16, count: 1, little: true},
	} {
		got, err := tagOf(item(1, in, pb.WireType_UINT16), true)
		if err != nil || got != want {
			t.Errorf("%q: %+v, %v (want %+v)", in, got, err, want)
		}
	}
	for _, in := range []string{"123:2", "0x123:64", "0x20000000", "0x123:", "0x123:-1", "0x:1", "0x123/2", "0x123:2:16", "0x123456789",
		"xl:0x800", "xl:0x1@256", "xl:0x1:2048", "isotp:0x7E0/0x18DAF110", "isotp:0x7E0", "isotp:0x7E0/0x7E8:4095", "isotp-ext:0x6F1/0x612",
		"isotp:0x6F1.12/0x612.F1", "Engine", "Engine.Speed.Raw", "1Engine.Speed", "bus:temperature", "bus:"} {
		if _, err := tagOf(item(1, in, pb.WireType_UINT8), true); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
	// What the wire type cannot do there.
	for _, it := range []*pb.Item{
		item(1, "0x123:62", pb.WireType_UINT32),
		item(1, "0x123:57", pb.WireType_FLOAT64),
		item(1, "0x123", pb.WireType_STRING),
		item(1, "xl:0x1:2045", pb.WireType_UINT32),
		item(1, "Engine.Speed", pb.WireType_BYTES),
		item(1, "bus:state", pb.WireType_UINT8),
		item(1, "bus:rxFrames", pb.WireType_STRING),
		{Address: "Engine.Speed", WireType: pb.WireType_UINT16, Count: 2, BitIndex: -1},
		{Address: "0x123:0", WireType: pb.WireType_UINT16, Count: 33, BitIndex: -1},
		{Address: "0x123:0", WireType: pb.WireType_BOOL, BitIndex: 8},
	} {
		if _, err := tagOf(it, true); err == nil {
			t.Errorf("%s as %s (count %d, bit %d) was accepted", it.Address, it.WireType, it.Count, it.BitIndex)
		}
	}
	for in, want := range map[string]string{
		"0x00000123:4": "0x00000123:4", "0x18fef100": "0x18FEF100", "0x0123": "0x123", "xl:0x07f@0:3": "xl:0x7F:3",
		"isotp-ext:0x6f1.12/0x612.f1": "isotp-ext:0x6F1.12/0x612.F1", "isotp:0x18da10f1/0x18daf110:2": "isotp:0x18DA10F1/0x18DAF110:2",
		" Engine.Speed ": "Engine.Speed",
	} {
		w := pb.WireType_BYTES
		if !strings.HasPrefix(strings.TrimSpace(in), "0x") && !strings.Contains(in, ":") {
			w = pb.WireType_FLOAT64
		}
		if a, err := (Protocol{}).Validate(item(1, in, w)); err != nil || a != want {
			t.Errorf("%q normalised to %q, %v (want %q)", in, a, err, want)
		}
	}
}

func TestValuesComeOutOfTheirBytes(t *testing.T) {
	data := []byte{0x34, 0x12, 0x2E, 0xFB, 0x00, 0x00, 0x48, 0x41}
	cases := []struct {
		it   *pb.Item
		want any
	}{
		{item(1, "0x1:0", pb.WireType_UINT16), uint64(0x1234)},
		{&pb.Item{Address: "0x1:0", WireType: pb.WireType_UINT16, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1}, uint64(0x3412)},
		{item(1, "0x1:2", pb.WireType_INT16), int64(-1234)},
		{item(1, "0x1:4", pb.WireType_FLOAT32), float64(12.5)},
		{item(1, "0x1:3", pb.WireType_INT8), int64(-5)},
		{&pb.Item{Address: "0x1:2", WireType: pb.WireType_BOOL, BitIndex: 1}, true},
		{&pb.Item{Address: "0x1:2", WireType: pb.WireType_BOOL, BitIndex: 0}, false},
		{item(1, "0x1:6", pb.WireType_BYTES), []byte{0x00, 0x48, 0x41}[1:]},
		{item(1, "0x1", pb.WireType_BYTES), data},
		{&pb.Item{Address: "0x1:0", WireType: pb.WireType_UINT8, Count: 3, BitIndex: -1}, []any{uint64(0x34), uint64(0x12), uint64(0x2E)}},
	}
	for _, c := range cases {
		p, err := tagOf(c.it, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decode(p, data)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: %v, %v (want %v)", c.it.Address, c.it.WireType, got, err, c.want)
		}
	}
	// A frame shorter than the point: no value.
	p, _ := tagOf(item(1, "0x1:4", pb.WireType_UINT32), true)
	if _, err := decode(p, data[:6]); err == nil {
		t.Error("read past the payload")
	}
}

func TestWritesKeepTheRestOfTheFrame(t *testing.T) {
	base := []byte{1, 2, 3, 4}
	cases := []struct {
		it   *pb.Item
		v    any
		want []byte
	}{
		{item(1, "0x1:1", pb.WireType_UINT16), uint64(0xBEEF), []byte{1, 0xEF, 0xBE, 4}},
		{&pb.Item{Address: "0x1:1", WireType: pb.WireType_UINT16, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1}, uint64(0xBEEF), []byte{1, 0xBE, 0xEF, 4}},
		{item(1, "0x1:4", pb.WireType_FLOAT32), float64(42.5), []byte{1, 2, 3, 4, 0, 0, 0x2A, 0x42}},
		{&pb.Item{Address: "0x1:0", WireType: pb.WireType_BOOL, BitIndex: 7}, true, []byte{0x81, 2, 3, 4}},
		{&pb.Item{Address: "0x1:1", WireType: pb.WireType_BOOL, BitIndex: 1}, false, []byte{1, 0, 3, 4}},
		{item(1, "0x1:2", pb.WireType_BYTES), []byte{9, 9, 9}, []byte{1, 2, 9, 9, 9}},
		{item(1, "0x1", pb.WireType_BYTES), []byte{7}, []byte{7}},
		{&pb.Item{Address: "0x1:0", WireType: pb.WireType_INT8, Count: 2, BitIndex: -1}, []any{float64(-1), float64(2)}, []byte{0xFF, 2, 3, 4}},
	}
	for _, c := range cases {
		p, err := tagOf(c.it, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := encode(p, base, c.v, classicBytes)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s = %v: % X, %v (want % X)", c.it.Address, c.it.WireType, c.v, got, err, c.want)
		}
	}
	for _, c := range []struct {
		it *pb.Item
		v  any
	}{
		{item(1, "0x1:0", pb.WireType_UINT8), uint64(256)},
		{item(1, "0x1:4", pb.WireType_BYTES), []byte{1, 2, 3, 4, 5}},
		{item(1, "0x1:6", pb.WireType_UINT32), uint64(1)},
		{item(1, "0x1:0", pb.WireType_BOOL), "on"},
	} {
		p, _ := tagOf(c.it, true)
		if _, err := encode(p, base, c.v, classicBytes); err == nil {
			t.Errorf("%s = %v was written", c.it.Address, c.v)
		}
	}
}

func TestTheSettingsAreChecked(t *testing.T) {
	for _, bad := range []string{`{}`, `{"interface":"can 0"}`, `{"interface":"can0","byteOrder":"middle"}`, `{"interface":"can0","staleMs":-1}`,
		`{"interface":"can0","frames":"xxl"}`, `{"transport":"serial"}`, `{"transport":"tcp","host":"gw"}`, `{"transport":"usb","interface":"can0"}`,
		`{"transport":"serial","serialPort":"COM3","frames":"xl"}`, `{"transport":"serial","serialPort":"COM3","bitrate":300000}`,
		`{"transport":"tcp","host":"gw","port":4001,"dataBitrate":1000000}`, `{"interface":"can0","isotpFD":true}`,
		`{"interface":"can0","database":"BO_ nonsense"}`, `{"interface":"can0","database":"VERSION \"\"\n"}`} {
		if _, err := (Protocol{}).Dial(context.Background(), bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	_, err := (Protocol{}).Dial(context.Background(), `{"interface":"nocan9"}`)
	if err == nil || !strings.Contains(err.Error(), "no CAN interface nocan9") {
		t.Errorf("a missing interface: %v", err)
	}
	_, err = (Protocol{}).Dial(context.Background(), `{"transport":"tcp","host":"127.0.0.1","port":1,"timeoutMs":500}`)
	if err == nil || !strings.Contains(err.Error(), "slcan adapter at 127.0.0.1:1") {
		t.Errorf("a closed port: %v", err)
	}
}

// onBus dials onto go-canbus's in-process bus instead of an interface, with a device (a port of its own) on it.
func onBus(t *testing.T, config map[string]any) (*conn, *virtual.Bus, *virtual.Port) {
	t.Helper()
	return onBusWith(t, config, virtual.Config{Name: "gateway-can"})
}

// onBusWith is onBus on a virtual bus of these settings.
func onBusWith(t *testing.T, config map[string]any, vc virtual.Config) (*conn, *virtual.Bus, *virtual.Port) {
	t.Helper()
	vb := virtual.New(vc)
	t.Cleanup(func() { _ = vb.Close() })
	saved := canlink.Transports
	canlink.Transports.SocketCAN = func(_ string, frames string) (canbus.Transport, error) {
		switch frames {
		case "fd":
			return vb.Open(virtual.WithFD(), virtual.WithFilters(canlink.ErrorFrames))
		case "xl":
			return vb.Open(virtual.WithFD(), virtual.WithXL(), virtual.WithFilters(canlink.ErrorFrames))
		}
		return vb.Open(virtual.WithFilters(canlink.ErrorFrames))
	}
	canlink.Transports.Up = func(string) error { return nil }
	t.Cleanup(func() { canlink.Transports = saved })
	device, err := vb.Open(virtual.WithFD(), virtual.WithXL())
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"interface": "vcan9", "timeoutMs": 500}
	for k, v := range config {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	c, err := (Protocol{}).Dial(context.Background(), string(raw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn), vb, device
}

func send(t *testing.T, device *virtual.Port, f canbus.Frame, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if err := device.Send(context.Background(), &f); err != nil {
		t.Fatal(err)
	}
}

func receive(t *testing.T, device *virtual.Port) canbus.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var f canbus.Frame
	if err := device.Receive(ctx, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func write(t *testing.T, c *conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.ItemId, v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func TestReadsSubscriptionsAndWritesOnABus(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"staleMs": 300})
	speed := item(1, "0x18FEF100:1", pb.WireType_UINT16)
	gear := item(2, "0x18FEF100:7", pb.WireType_INT8)

	// Nothing has come with the identifier yet: bad, after the timeout.
	vals, err := c.Read(context.Background(), []*pb.Item{speed})
	if err != nil || vals[0].GetQuality() != drv.QualityBad {
		t.Fatalf("before any frame: %v, %v", vals, err)
	}

	got := make(chan []*pb.Value, 10)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{speed, gear}, 100, func(v []*pb.Value) { got <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f, err := canbus.NewExtended(0x18FEF100, []byte{0xA5, 0x40, 0x1F, 0x12, 0x34, 0x56, 0x78, 0xFB})
	send(t, device, f, err)
	select {
	case v := <-got:
		if len(v) != 2 || v[0].GetU() != 8000 || v[1].GetI() != -5 || v[0].GetQuality() != drv.QualityGood {
			t.Fatalf("reported %v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no report")
	}
	vals, err = c.Read(context.Background(), []*pb.Item{speed, gear})
	if err != nil || vals[0].GetU() != 8000 || vals[1].GetI() != -5 {
		t.Fatalf("read %v, %v", vals, err)
	}

	// Silent past staleMs: reads and the subscription say stale.
	time.Sleep(400 * time.Millisecond)
	vals, _ = c.Read(context.Background(), []*pb.Item{speed})
	if vals[0].GetQuality() != drv.QualityStale || vals[0].GetU() != 8000 {
		t.Fatalf("after silence: %v", vals)
	}
	select {
	case v := <-got:
		if v[0].GetQuality() != drv.QualityStale {
			t.Fatalf("subscription after silence: %v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no stale report")
	}

	// A frame carries all its values: a value that may not take the others with it is not sent.
	if st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: speed, Value: drv.ToValue(1, uint64(1), 0), Alone: true}}); err != nil || st[0].GetCause().GetCode() != drv.CauseShared {
		t.Fatalf("written alone: %v, %v", st, err)
	}

	// A write lays its value over the last frame and sends it, extended.
	if st := write(t, c, speed, uint64(4242)); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	f = receive(t, device)
	if f.ID != 0x18FEF100 || !f.IsExtended() || f.IsFD() {
		t.Errorf("sent with id %08X (extended %v, fd %v)", uint32(f.ID), f.IsExtended(), f.IsFD())
	}
	if want := []byte{0xA5, 0x92, 0x10, 0x12, 0x34, 0x56, 0x78, 0xFB}; !reflect.DeepEqual(f.Payload(), want) {
		t.Errorf("sent % X, want % X", f.Payload(), want)
	}
	vals, _ = c.Read(context.Background(), []*pb.Item{speed})
	if vals[0].GetU() != 4242 || vals[0].GetQuality() != drv.QualityGood {
		t.Errorf("read back %v", vals)
	}

	// A standard identifier, a float; an extended one written with all eight digits.
	if st := write(t, c, item(3, "0x123:4", pb.WireType_FLOAT32), -2.25); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	if f = receive(t, device); f.ID != 0x123 || f.IsExtended() || f.Len != 8 ||
		math.Float32frombits(binary.LittleEndian.Uint32(f.Data[4:])) != -2.25 {
		t.Errorf("sent %+v", f)
	}
	if st := write(t, c, item(4, "0x00000123:0", pb.WireType_UINT8), uint64(7)); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	if f = receive(t, device); f.ID != 0x123 || !f.IsExtended() {
		t.Errorf("sent %+v", f)
	}
	// A classical connection does not write past eight bytes.
	if st := write(t, c, item(5, "0x124:8", pb.WireType_UINT8), uint64(1)); st.GetOk() || !strings.Contains(st.GetError(), "frames: fd") {
		t.Errorf("a ninth byte on a classical bus: %v", st)
	}
}

func TestCANFDFramesAreReadAndWritten(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"frames": "fd", "brs": true})
	data := make([]byte, 64)
	binary.LittleEndian.PutUint32(data[60:], 0xCAFEF00D)
	f, err := canbus.NewFD(0x110, false, true, data)
	send(t, device, f, err)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "0x110:60", pb.WireType_UINT32)})
	if err != nil || vals[0].GetU() != 0xCAFEF00D {
		t.Fatalf("read %v, %v", vals, err)
	}
	// Written over the last FD frame: an FD frame again, its length kept.
	if st := write(t, c, item(1, "0x110:8", pb.WireType_FLOAT64), 3.5); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	f = receive(t, device)
	if !f.IsFD() || f.Flags&canbus.FlagBRS == 0 || f.Len != 64 || math.Float64frombits(binary.LittleEndian.Uint64(f.Data[8:])) != 3.5 ||
		binary.LittleEndian.Uint32(f.Data[60:]) != 0xCAFEF00D {
		t.Errorf("sent %v", f)
	}
	// An identifier never seen: classical up to eight bytes, FD (padded to a valid length) beyond.
	if st := write(t, c, item(2, "0x210:0", pb.WireType_UINT16), uint64(5)); !st.GetOk() {
		t.Fatal(st)
	}
	if f = receive(t, device); f.IsFD() || f.Len != 2 {
		t.Errorf("sent %v", f)
	}
	if st := write(t, c, item(3, "0x211:9", pb.WireType_UINT8), uint64(5)); !st.GetOk() {
		t.Fatal(st)
	}
	if f = receive(t, device); !f.IsFD() || f.Len != 12 || f.Data[9] != 5 {
		t.Errorf("sent %v", f)
	}
}

func TestCANXLFramesAreReadAndWritten(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"frames": "xl"})
	data := make([]byte, 100)
	binary.BigEndian.PutUint16(data[98:], 0xBEEF)
	x := canbus.XLFrame{Priority: 0x120, VCID: 3, SDT: 0x07, AF: 0xAABBCCDD, Data: data}
	if err := device.SendXL(context.Background(), &x); err != nil {
		t.Fatal(err)
	}
	vals, err := c.Read(context.Background(), []*pb.Item{
		{ItemId: 1, Address: "xl:0x120@3:98", WireType: pb.WireType_UINT16, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1},
		item(2, "xl:0x120:98", pb.WireType_UINT16), // another VCID: nothing
	})
	if err != nil || vals[0].GetU() != 0xBEEF || vals[1].GetQuality() != drv.QualityBad {
		t.Fatalf("read %v, %v", vals, err)
	}
	if st := write(t, c, item(1, "xl:0x120@3:500", pb.WireType_INT32), int64(-7)); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got canbus.XLFrame
	if err := device.ReceiveXL(ctx, &got); err != nil {
		t.Fatal(err)
	}
	if got.Priority != 0x120 || got.VCID != 3 || got.SDT != 7 || got.AF != 0xAABBCCDD || len(got.Data) != 504 ||
		int32(binary.LittleEndian.Uint32(got.Data[500:])) != -7 || got.Data[99] != 0xEF {
		t.Errorf("sent prio %X vcid %d sdt %d af %X, %d bytes", got.Priority, got.VCID, got.SDT, got.AF, len(got.Data))
	}
	// A classical connection has no CAN XL points.
	c2, _, _ := onBus(t, nil)
	if vals, _ := c2.Read(context.Background(), []*pb.Item{item(1, "xl:0x120:0", pb.WireType_UINT8)}); vals[0].GetQuality() != drv.QualityBad {
		t.Errorf("an XL point on a classical connection: %v", vals)
	}
}

func TestRemoteFramesAskForAFrame(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"remoteRequest": true, "timeoutMs": 1000})
	// The device answers a remote frame for 0x101 with its value.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var f canbus.Frame
		for device.Receive(ctx, &f) == nil {
			if f.IsRemote() && f.ID == 0x101 {
				answer, _ := canbus.NewStandard(0x101, []byte{0x2A, 0x00})
				_ = device.Send(ctx, &answer)
				return
			}
		}
	}()
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "0x101:0", pb.WireType_UINT16)})
	if err != nil || vals[0].GetU() != 42 || vals[0].GetQuality() != drv.QualityGood {
		t.Fatalf("read %v, %v", vals, err)
	}
	// A frame from before the request does not answer it.
	start := time.Now()
	vals, _ = c.Read(context.Background(), []*pb.Item{item(1, "0x101:0", pb.WireType_UINT16)})
	if vals[0].GetQuality() != drv.QualityBad || time.Since(start) < 900*time.Millisecond {
		t.Errorf("unanswered request: %v", vals)
	}
}

func TestListenOnlySendsNothing(t *testing.T) {
	c, _, _ := onBus(t, map[string]any{"listenOnly": true})
	if st := write(t, c, item(1, "0x300:0", pb.WireType_UINT8), uint64(1)); st.GetOk() || !strings.Contains(st.GetError(), "only listens") {
		t.Errorf("written: %v", st)
	}
}

func TestISOTPMessagesAreReadAndWritten(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"isotpPadding": true, "timeoutMs": 1000})
	db, err := canbus.NewBus(device)
	if err != nil {
		t.Fatal(err)
	}
	ecu, err := isotp.Dial(db, isotp.Config{TxID: 0x7E8, RxID: 0x7E0, Padding: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ecu.Close()
	vin := item(1, "isotp:0x7E0/0x7E8:3", pb.WireType_BYTES)
	count := item(2, "isotp:0x7E0/0x7E8:1", pb.WireType_UINT16)
	// The first read opens the link; the ECU then sends a message of several frames.
	if vals, _ := c.Read(context.Background(), []*pb.Item{count}); vals[0].GetQuality() != drv.QualityBad {
		t.Fatalf("before any message: %v", vals)
	}
	msg := append([]byte{0x62, 0x39, 0x30}, []byte("WVWZZZ1JZ3W386752")...)
	if err := ecu.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	vals, err := c.Read(context.Background(), []*pb.Item{vin, count})
	if err != nil || string(vals[0].GetRaw()) != "WVWZZZ1JZ3W386752" || vals[1].GetU() != 0x3039 {
		t.Fatalf("read %v, %v", vals, err)
	}
	// A write sends a message: the bytes point's bytes, a number laid over the last message written.
	if st := write(t, c, item(3, "isotp:0x7E0/0x7E8", pb.WireType_BYTES), []byte{0x22, 0xF1, 0x90, 1, 2, 3, 4, 5, 6, 7}); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := ecu.Receive(ctx)
	if err != nil || !reflect.DeepEqual(got, []byte{0x22, 0xF1, 0x90, 1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("received % X, %v", got, err)
	}
	if st := write(t, c, item(4, "isotp:0x7E0/0x7E8:1", pb.WireType_UINT16), uint64(0xF187)); !st.GetOk() {
		t.Fatalf("write: %v", st)
	}
	if got, err = ecu.Receive(ctx); err != nil || !reflect.DeepEqual(got, []byte{0x22, 0x87, 0xF1, 1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("received % X, %v", got, err)
	}
	// A read after a write waits for the device's answer, not the message from before it.
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = ecu.Send(context.Background(), []byte{0x62, 0xAB, 0xCD})
	}()
	if vals, err := c.Read(context.Background(), []*pb.Item{count}); err != nil || vals[0].GetU() != 0xCDAB {
		t.Fatalf("the answer: %v, %v", vals, err)
	}
	// A subscription is told of each message.
	reports := make(chan []*pb.Value, 4)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{vin}, 100, func(v []*pb.Value) { reports <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	<-reports // what is known now
	if err := ecu.Send(context.Background(), []byte{0x62, 0, 0, 'X'}); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-reports:
		if string(v[0].GetRaw()) != "X" {
			t.Errorf("reported %v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no report")
	}
}

// testDBC is a database with scaled, signed, big-endian, float, described and multiplexed signals.
const testDBC = `VERSION ""

NS_ :

BS_:

BU_: Device Gateway

BO_ 256 Status: 8 Device
 SG_ Counter : 0|16@1+ (1,0) [0|65535] "" Gateway
 SG_ Offset : 16|16@1- (0.1,0) [-3276.8|3276.7] "bar" Gateway
 SG_ Level : 32|32@1- (1,0) [0|0] "m" Gateway

BO_ 2566844672 Engine: 8 Device
 SG_ Running : 0|1@1+ (1,0) [0|1] "" Gateway
 SG_ Speed : 8|16@1+ (0.125,0) [0|8031.875] "rpm" Gateway
 SG_ Code : 31|32@0+ (1,0) [0|4294967295] "" Gateway
 SG_ Gear : 56|8@1- (1,0) [-125|125] "" Gateway

BO_ 768 Command: 8 Gateway
 SG_ Setpoint : 0|16@1+ (0.5,0) [0|1000] "%" Device
 SG_ Mode : 16|8@1+ (1,0) [0|3] "" Device

BO_ 1024 Mux: 8 Device
 SG_ Sel M : 0|8@1+ (1,0) [0|255] "" Gateway
 SG_ A m0 : 8|16@1+ (1,0) [0|65535] "" Gateway
 SG_ B m1 : 8|16@1+ (2,0) [0|131070] "" Gateway

CM_ SG_ 768 Setpoint "The pump's speed setpoint";
BA_DEF_ BO_ "GenMsgCycleTime" INT 0 10000;
BA_ "GenMsgCycleTime" BO_ 256 100;
VAL_ 768 Mode 0 "Off" 1 "Manual" 2 "Auto" 3 "Service" ;
SIG_VALTYPE_ 256 Level : 1;
`

// databases are the same messages in each format a CAN database comes in: DBC (testDBC), KCD and AUTOSAR ARXML
// (testdata/rig.kcd, testdata/rig.arxml, the rig's device as each format describes it).
func databases(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{"dbc": testDBC}
	for format, file := range map[string]string{"kcd": "testdata/rig.kcd", "arxml": "testdata/rig.arxml"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		out[format] = string(b)
	}
	return out
}

func TestSignalsAreDecodedAndWrittenAsTheDatabaseSays(t *testing.T) {
	for format, database := range databases(t) {
		t.Run(format, func(t *testing.T) {
			c, _, device := onBus(t, map[string]any{"database": database})
			status := make([]byte, 8)
			binary.LittleEndian.PutUint16(status, 77)
			binary.LittleEndian.PutUint16(status[2:], uint16(0xFB2E)) // -1234
			binary.LittleEndian.PutUint32(status[4:], math.Float32bits(12.5))
			f, err := canbus.NewStandard(0x100, status)
			send(t, device, f, err)
			f, err = canbus.NewExtended(0x18FEF100, []byte{0xA5, 0x40, 0x1F, 0x12, 0x34, 0x56, 0x78, 0xFB})
			send(t, device, f, err)
			f, err = canbus.NewStandard(0x400, []byte{0, 0xE8, 0x03})
			send(t, device, f, err)
			f, err = canbus.NewStandard(0x400, []byte{1, 0x2C, 0x01})
			send(t, device, f, err)
			vals, err := c.Read(context.Background(), []*pb.Item{
				item(1, "Status.Counter", pb.WireType_UINT16),
				item(2, "Status.Offset", pb.WireType_FLOAT64),
				item(3, "Status.Level", pb.WireType_FLOAT32),
				item(4, "Engine.Speed", pb.WireType_FLOAT64),
				item(5, "Engine.Code", pb.WireType_UINT32),
				item(6, "Engine.Gear", pb.WireType_INT8),
				item(7, "Engine.Running", pb.WireType_BOOL),
				item(8, "Mux.A", pb.WireType_UINT16), // the frame with switch 0, though 1 came after it
				item(9, "Mux.B", pb.WireType_FLOAT64),
				item(10, "Status.Offset", pb.WireType_INT16), // rounded
				item(11, "Status.Nothing", pb.WireType_INT16),
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []any{uint64(77), -123.4, 12.5, 1000.0, uint64(0x12345678), int64(-5), true, uint64(1000), 600.0, int64(-123), nil}
			for i, w := range want {
				x, _ := drv.FromValue(vals[i])
				if w == nil {
					if vals[i].GetQuality() != drv.QualityBad {
						t.Errorf("%d: %v", i, vals[i])
					}
					continue
				}
				if f, ok := w.(float64); ok {
					if g, ok := x.(float64); !ok || math.Abs(g-f) > 1e-9 {
						t.Errorf("%d: %v (want %v)", i, x, w)
					}
				} else if !reflect.DeepEqual(x, w) {
					t.Errorf("%d: %#v (want %#v)", i, x, w)
				}
			}

			// A write lays the signal into its message (scaled; a description by name), keeping the others.
			if st := write(t, c, item(1, "Command.Setpoint", pb.WireType_FLOAT64), 42.5); !st.GetOk() {
				t.Fatalf("write: %v", st)
			}
			if f = receive(t, device); f.ID != 0x300 || f.Len != 8 || binary.LittleEndian.Uint16(f.Data[:]) != 85 {
				t.Errorf("sent %v", f)
			}
			if st := write(t, c, item(2, "Command.Mode", pb.WireType_STRING), "Auto"); !st.GetOk() {
				t.Fatalf("write: %v", st)
			}
			if f = receive(t, device); f.Data[2] != 2 || binary.LittleEndian.Uint16(f.Data[:]) != 85 {
				t.Errorf("sent %v", f)
			}
			vals, _ = c.Read(context.Background(), []*pb.Item{item(1, "Command.Mode", pb.WireType_STRING), item(2, "Command.Setpoint", pb.WireType_FLOAT32)})
			if vals[0].GetS() != "Auto" || vals[1].GetD() != 42.5 {
				t.Errorf("read back %v", vals)
			}
			for v, problem := range map[any]string{"Sideways": "not one of Mode's values", 2000.0: "outside Setpoint's range"} {
				w := pb.WireType_STRING
				a := "Command.Mode"
				if _, ok := v.(float64); ok {
					w, a = pb.WireType_FLOAT64, "Command.Setpoint"
				}
				if st := write(t, c, item(1, a, w), v); st.GetOk() || !strings.Contains(st.GetError(), problem) {
					t.Errorf("%v written: %v", v, st)
				}
			}
			// A multiplexed signal sets its switch.
			if st := write(t, c, item(1, "Mux.B", pb.WireType_FLOAT64), 10.0); !st.GetOk() {
				t.Fatal(st)
			}
			if f = receive(t, device); f.Data[0] != 1 || binary.LittleEndian.Uint16(f.Data[1:]) != 5 {
				t.Errorf("sent %v", f)
			}
		})
	}
}

func TestEachDatabaseFormatBrowsesAlike(t *testing.T) {
	for format, database := range databases(t) {
		t.Run(format, func(t *testing.T) {
			c, _, _ := onBus(t, map[string]any{"database": database})
			nodes := map[string]*pb.BrowseNode{}
			if err := c.Browse(context.Background(), &pb.BrowseRequest{Depth: 2}, func(n *pb.BrowseNode) error {
				nodes[n.Address] = n
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for address, want := range map[string]string{"0x100": "Status", "0x18FEF100": "Engine", "0x300": "Command", "0x400": "Mux",
				"Engine.Code": "Code", "Mux.A": "A", "Mux.B": "B"} {
				if n := nodes[address]; n == nil || n.Name != want {
					t.Errorf("%s: %v", address, n)
				}
			}
			if n := nodes["Command.Setpoint"]; n == nil || n.WireType != pb.WireType_FLOAT64 || !strings.Contains(n.Description, "%; The pump's speed setpoint") {
				t.Errorf("a scaled, commented signal: %v", n)
			}
			if n := nodes["Command.Mode"]; n == nil || !strings.Contains(n.Description, "2 Auto") {
				t.Errorf("a described signal: %v", n)
			}
			if n := nodes["Status.Offset"]; n == nil || !strings.HasPrefix(n.Description, "bar") {
				t.Errorf("a signal with a unit: %v", n)
			}
		})
	}
}

func TestBrowseListsTheDatabaseTheBusAndItsState(t *testing.T) {
	c, _, device := onBus(t, map[string]any{"database": testDBC})
	f, err := canbus.NewStandard(0x555, []byte{1, 2, 3})
	send(t, device, f, err)
	var nodes []*pb.BrowseNode
	collect := func(n *pb.BrowseNode) error { nodes = append(nodes, n); return nil }
	if err := c.Browse(context.Background(), &pb.BrowseRequest{Depth: 2}, collect); err != nil {
		t.Fatal(err)
	}
	byAddress := map[string]*pb.BrowseNode{}
	for _, n := range nodes {
		byAddress[n.Address] = n
	}
	for address, want := range map[string]string{
		"0x100": "Status", "0x18FEF100": "Engine", "Command.Setpoint": "Setpoint", "Mux.B": "B", "0x555": "0x555", "bus": "Bus", "bus:state": "state",
	} {
		if n := byAddress[address]; n == nil || n.Name != want {
			t.Errorf("%s: %v", address, n)
		}
	}
	if n := byAddress["Command.Setpoint"]; n.Parent != "0x300" || n.WireType != pb.WireType_FLOAT64 || !strings.Contains(n.Description, "%; The pump's speed setpoint") {
		t.Errorf("a signal: %v", n)
	}
	if n := byAddress["Command.Mode"]; n.WireType != pb.WireType_UINT64 || !strings.Contains(n.Description, "2 Auto") {
		t.Errorf("a described signal: %v", n)
	}
	if n := byAddress["Engine.Running"]; n.WireType != pb.WireType_BOOL {
		t.Errorf("a bit: %v", n)
	}
	nodes = nil
	if err := c.Browse(context.Background(), &pb.BrowseRequest{From: "0x18FEF100", Depth: 1}, collect); err != nil || len(nodes) != 4 {
		t.Errorf("one message's signals: %v, %v", nodes, err)
	}
	if err := c.Browse(context.Background(), &pb.BrowseRequest{From: "0x555", Depth: 1}, collect); err == nil {
		t.Error("a frame the database does not define has signals")
	}
}

func TestTheBusSaysItsState(t *testing.T) {
	c, vb, device := onBus(t, nil)
	f, err := canbus.NewStandard(0x1, []byte{1})
	send(t, device, f, err)
	if err := vb.InjectError(context.Background(), canbus.ErrorInfo{Class: canbus.ErrClassController | canbus.ErrClassCounters,
		Controller: canbus.CtrlRxPassive, TxErrors: 12, RxErrors: 130, CountersValid: true}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "bus:state", pb.WireType_STRING), item(2, "bus:rxErrors", pb.WireType_UINT16),
		item(3, "bus:txErrors", pb.WireType_UINT8), item(4, "bus:rxFrames", pb.WireType_UINT64), item(5, "bus:errorFrames", pb.WireType_UINT32)})
	if err != nil || vals[0].GetS() != "passive" || vals[1].GetU() != 130 || vals[2].GetU() != 12 || vals[3].GetU() < 1 || vals[4].GetU() != 1 {
		t.Errorf("read %v, %v", vals, err)
	}
	if st := write(t, c, item(1, "bus:state", pb.WireType_STRING), "active"); st.GetOk() {
		t.Error("the bus's state was written")
	}
}

func TestDiscoverFindsTheCANInterfaces(t *testing.T) {
	if _, err := canlink.Interfaces(); err != nil {
		t.Skipf("no SocketCAN here: %v", err)
	}
	var found []*pb.DiscoveredDevice
	if err := (Protocol{}).Discover(context.Background(), &pb.DiscoverRequest{}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range found {
		var cfg Config
		if err := json.Unmarshal([]byte(d.ConfigJson), &cfg); err != nil || cfg.Interface != d.Name || cfg.check() != nil {
			t.Errorf("%s: %s, %v", d.Name, d.ConfigJson, err)
		}
	}
}
