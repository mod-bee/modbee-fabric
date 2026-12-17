// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// The CAN driver against the rig's bus and device (edge/rig/can): vcan0 on the host, can_sim.py on it - classical,
// CAN FD and CAN XL frames, a remote frame answered, the kernel's ISO-TP as the other end of the gateway's userspace
// ISO-TP, and an slcan adapter behind a serial server bridged onto the bus.
//
//	docker run -d --name modbee-edge-rig-can-manual --log-opt max-size=10m --log-opt max-file=2 --privileged --network host -v /lib/modules:/lib/modules:ro modbee-rig-can:g0
//	go test -tags rig ./internal/can/ -v
//	CAN_RIG_CONTAINER=modbee-edge-rig-can-manual go test -tags rig ./internal/can/ -run Reconnect -v   # stops and starts it
package can

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const rigCfg = `{"interface":"vcan0","timeoutMs":2000,"staleMs":1000}`

func rigDial(t *testing.T) *conn {
	return rigDialWith(t, rigCfg)
}

func rigDialWith(t *testing.T, cfg string) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func bit(id uint32, address string, b int32) *pb.Item {
	return &pb.Item{ItemId: id, Address: address, WireType: pb.WireType_BOOL, BitIndex: b}
}

func TestRigReadsTheDevicesFrames(t *testing.T) {
	c := rigDial(t)
	if id, err := c.Identity(context.Background()); err != nil || id == "" {
		t.Fatalf("identity %q, %v", id, err)
	}
	items := []*pb.Item{
		item(1, "0x100:2", pb.WireType_INT16),
		item(2, "0x100:4", pb.WireType_FLOAT32),
		item(3, "0x18FEF100:1", pb.WireType_UINT16),
		{ItemId: 4, Address: "0x18FEF100:3", WireType: pb.WireType_UINT32, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1},
		item(5, "0x18FEF100:7", pb.WireType_INT8),
		bit(6, "0x18FEF100:0", 0),
		bit(7, "0x18FEF100:0", 1),
		item(8, "0x18FEF100", pb.WireType_BYTES),
	}
	vals, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range vals {
		if v.GetQuality() != drv.QualityGood {
			t.Fatalf("%s: quality %d", items[i].Address, v.GetQuality())
		}
	}
	if vals[0].GetI() != -1234 || vals[1].GetD() != 12.5 || vals[2].GetU() != 8000 || vals[3].GetU() != 0x12345678 ||
		vals[4].GetI() != -5 || !vals[5].GetB() || vals[6].GetB() || len(vals[7].GetRaw()) != 8 {
		t.Fatalf("read %v", vals)
	}

	// The counter moves, and a subscription reports it as frames come.
	counter := item(9, "0x100:0", pb.WireType_UINT16)
	got := make(chan uint64, 50)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{counter}, 100, func(v []*pb.Value) { got <- v[0].GetU() })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	first, seen := <-got, 0
	deadline := time.After(3 * time.Second)
	for seen < 3 {
		select {
		case n := <-got:
			if n != first {
				seen++
			}
		case <-deadline:
			t.Fatalf("the counter reported %d changes", seen)
		}
	}
}

func TestRigWritesAreReadBack(t *testing.T) {
	c := rigDial(t)
	points := []struct {
		it     *pb.Item
		values [2]any
	}{
		{item(1, "0x300:0", pb.WireType_UINT16), [2]any{uint64(4242), uint64(1)}},
		{item(2, "0x300:2", pb.WireType_INT16), [2]any{int64(-300), int64(7)}},
		{item(3, "0x300:4", pb.WireType_FLOAT32), [2]any{42.5, -2.25}},
		{bit(4, "0x300:3", 6), [2]any{true, false}},
		{&pb.Item{ItemId: 5, Address: "0x18EF00F9:0", WireType: pb.WireType_UINT32, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1}, [2]any{uint64(0x12345678), uint64(1)}},
		{item(6, "0x18EF00F9:4", pb.WireType_INT32), [2]any{int64(-100000), int64(5)}},
	}
	for _, p := range points {
		for _, want := range p.values {
			st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: p.it, Value: drv.ToValue(p.it.ItemId, want, 0)}})
			if err != nil || !st[0].GetOk() {
				t.Fatalf("%s = %v: %v, %v", p.it.Address, want, st, err)
			}
			// Read back by a second connection: the device holds it (not just this connection's memory of it).
			other := rigDial(t)
			time.Sleep(250 * time.Millisecond)
			v, err := other.Read(context.Background(), []*pb.Item{p.it})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := drv.FromValue(v[0])
			if v[0].GetQuality() != drv.QualityGood || got != want {
				t.Errorf("%s: wrote %v, read back %v (quality %d)", p.it.Address, want, got, v[0].GetQuality())
			}
			_ = other.Close()
		}
	}
}

// The bus goes away (the rig's container stopped deletes vcan0): the connection says it failed, dialling again says why;
// it comes back, and so do good reads.
func TestRigReconnect(t *testing.T) {
	name := os.Getenv("CAN_RIG_CONTAINER")
	if name == "" {
		t.Skip("CAN_RIG_CONTAINER names the rig's container to stop and start")
	}
	c := rigDial(t)
	speed := item(1, "0x18FEF100:1", pb.WireType_UINT16)
	if v, err := c.Read(context.Background(), []*pb.Item{speed}); err != nil || v[0].GetU() != 8000 {
		t.Fatalf("before: %v, %v", v, err)
	}
	if out, err := exec.Command("docker", "stop", "-t", "2", name).CombinedOutput(); err != nil {
		t.Fatalf("docker stop: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "start", name).Run() })
	select {
	case err := <-c.Failed():
		t.Logf("failed: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the connection did not notice the bus going away")
	}
	if _, err := (Protocol{}).Dial(context.Background(), rigCfg); err == nil {
		t.Fatal("dialled a bus that is not there")
	} else {
		t.Logf("dial while gone: %v", err)
	}
	if out, err := exec.Command("docker", "start", name).CombinedOutput(); err != nil {
		t.Fatalf("docker start: %v %s", err, out)
	}
	var again drv.Conn
	for start := time.Now(); again == nil; time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > 15*time.Second {
			t.Fatal("no bus again")
		}
		again, _ = (Protocol{}).Dial(context.Background(), rigCfg)
	}
	defer again.Close()
	if v, err := again.Read(context.Background(), []*pb.Item{speed}); err != nil || v[0].GetU() != 8000 || v[0].GetQuality() != drv.QualityGood {
		t.Fatalf("after: %v, %v", v, err)
	}
}

// rigPoint is a point read from the rig with the value it must give, or written both ways and read back.
type rigPoint struct {
	it     *pb.Item
	want   any
	writes [2]any
}

func rigCheck(t *testing.T, c *conn, points []rigPoint) {
	t.Helper()
	for _, p := range points {
		if p.want != nil {
			v, err := c.Read(context.Background(), []*pb.Item{p.it})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := drv.FromValue(v[0]); v[0].GetQuality() != drv.QualityGood || !reflect.DeepEqual(got, p.want) {
				t.Errorf("%s: %#v (quality %d), want %#v", p.it.Address, got, v[0].GetQuality(), p.want)
			}
		}
		for _, want := range p.writes {
			if want == nil {
				continue
			}
			st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: p.it, Value: drv.ToValue(p.it.ItemId, want, 0)}})
			if err != nil || !st[0].GetOk() {
				t.Fatalf("%s = %v: %v, %v", p.it.Address, want, st, err)
			}
			time.Sleep(250 * time.Millisecond) // the device sends it back
			v, err := c.Read(context.Background(), []*pb.Item{p.it})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := drv.FromValue(v[0]); v[0].GetQuality() != drv.QualityGood || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: wrote %v, read back %#v (quality %d)", p.it.Address, want, got, v[0].GetQuality())
			}
		}
	}
}

func TestRigCANFD(t *testing.T) {
	c := rigDialWith(t, `{"interface":"vcan0","frames":"fd","brs":true,"timeoutMs":2000}`)
	rigCheck(t, c, []rigPoint{
		{it: item(1, "0x110:20", pb.WireType_FLOAT64), want: -6.5},
		{it: item(2, "0x110:60", pb.WireType_UINT32), want: uint64(0xCAFEF00D)},
		{it: item(3, "0x100:2", pb.WireType_INT16), want: int64(-1234)},
		{it: item(4, "0x310:40", pb.WireType_FLOAT64), writes: [2]any{3.5, -0.125}},
		{it: item(5, "0x310:62", pb.WireType_INT16), writes: [2]any{int64(-300), int64(7)}},
	})
}

func TestRigCANXL(t *testing.T) {
	c := rigDialWith(t, `{"interface":"vcan0","frames":"xl","timeoutMs":2000}`)
	rigCheck(t, c, []rigPoint{
		{it: &pb.Item{ItemId: 1, Address: "xl:0x120:98", WireType: pb.WireType_UINT16, ByteOrder: pb.ByteOrder_BIG, BitIndex: -1}, want: uint64(0xBEEF)},
		{it: item(2, "xl:0x320:1000", pb.WireType_FLOAT64), writes: [2]any{3.5, -0.125}},
		{it: item(3, "xl:0x320:2040", pb.WireType_INT64), writes: [2]any{int64(-1234567890123), int64(5)}},
	})
}

func TestRigRemoteFrameAndISOTP(t *testing.T) {
	c := rigDialWith(t, `{"interface":"vcan0","remoteRequest":true,"isotpPadding":true,"timeoutMs":3000}`)
	rigCheck(t, c, []rigPoint{
		{it: item(1, "0x101:0", pb.WireType_UINT32), want: uint64(12345678)},
		{it: item(2, "isotp:0x7E0/0x7E8:3", pb.WireType_BYTES), want: []byte("WVWZZZ1JZ3W386752")},
		{it: item(3, "isotp:0x7E1/0x7E9", pb.WireType_BYTES), writes: [2]any{[]byte("a message of several frames"), []byte{1}}},
		{it: item(4, "isotp:0x7E1/0x7E9:0", pb.WireType_UINT32), writes: [2]any{uint64(0x12345678), uint64(7)}},
	})
}

func TestRigSlcanBehindASerialServer(t *testing.T) {
	c := rigDialWith(t, `{"transport":"tcp","host":"127.0.0.1","port":20051,"frames":"fd","timeoutMs":2000}`)
	rigCheck(t, c, []rigPoint{
		{it: item(1, "0x18FEF100:1", pb.WireType_UINT16), want: uint64(8000)},
		{it: item(2, "0x110:60", pb.WireType_UINT32), want: uint64(0xCAFEF00D)},
		{it: item(3, "0x300:4", pb.WireType_FLOAT32), writes: [2]any{42.5, -2.25}},
		{it: item(4, "0x310:40", pb.WireType_FLOAT64), writes: [2]any{3.5, -0.125}},
	})
}

func TestRigDatabaseSignals(t *testing.T) {
	for format, database := range databases(t) {
		t.Run(format, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"interface": "vcan0", "timeoutMs": 2000, "database": database})
			c := rigDialWith(t, string(raw))
			rigCheck(t, c, []rigPoint{
				{it: item(1, "Status.Offset", pb.WireType_FLOAT32), want: -123.4},
				{it: item(2, "Engine.Code", pb.WireType_UINT32), want: uint64(0x12345678)},
				{it: item(3, "Engine.Speed", pb.WireType_FLOAT64), want: 1000.0},
				{it: item(4, "Mux.A", pb.WireType_UINT16), want: uint64(1000)},
				{it: item(5, "Mux.B", pb.WireType_FLOAT64), want: 600.0},
				{it: item(6, "Command.Mode", pb.WireType_STRING), writes: [2]any{"Service", "Off"}},
				{it: item(7, "Command.Setpoint", pb.WireType_FLOAT64), writes: [2]any{42.5, 10.0}},
			})
		})
	}
}
