// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func bitOf(id uint32, a string, w pb.WireType, n int32) *pb.Item {
	it := item(id, a, w)
	it.BitIndex = n
	return it
}

// opened: a connection to the device through the driver host, as the gateway has one.
func opened(t *testing.T, cfg map[string]any) *drv.Host {
	t.Helper()
	h := drv.NewHost("modbus", "test", TCP())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	js, _ := json.Marshal(cfg)
	links := &stream[pb.LinkEvent]{ctx: ctx, ch: make(chan *pb.LinkEvent, 16)}
	go func() {
		_ = h.Open(&pb.ConnectionSpec{ConnectionId: "plc1", Type: "modbus-tcp", ConfigJson: string(js)}, links)
	}()
	for deadline := time.After(5 * time.Second); ; {
		select {
		case ev := <-links.ch:
			if ev.GetState() == pb.LinkState_UP {
				return h
			}
		case <-deadline:
			t.Fatal("the connection did not come up")
		}
	}
}

func set(it *pb.Item, v any, alone bool) *pb.WriteItem {
	return &pb.WriteItem{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0), Alone: alone}
}

func hostWrite(t *testing.T, h *drv.Host, w *pb.WriteItem) *pb.WriteStatus {
	t.Helper()
	res, err := h.Write(context.Background(), &pb.WriteBatch{ConnectionId: "plc1", Items: []*pb.WriteItem{w}, TimeoutMs: 5000})
	if err != nil {
		t.Fatal(err)
	}
	return res.GetItems()[0]
}

// The bit of a register goes to the device as that bit: what the program changed beside it meanwhile stays.
func TestABitIsWrittenAloneWhereTheDeviceCan(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	h := opened(t, hostPort(addr))
	d.requests()
	for _, w := range []pb.WireType{pb.WireType_BOOL, pb.WireType_INT16} {
		d.holding[19] = 0b100000
		if st := hostWrite(t, h, set(bitOf(1, "holding-register:20", w, 3), true, true)); !st.GetOk() {
			t.Fatalf("%v: %s", w, st.GetError())
		}
		if d.holding[19] != 0b101000 {
			t.Fatalf("%v: register %b", w, d.holding[19])
		}
		if r := d.requests(); !reflect.DeepEqual(r, []string{"u1 fc22 19 &fff7 |0008"}) {
			t.Fatalf("%v: the device was asked %v", w, r)
		}
	}
}

// Every bit of a wider integer is found where the point's byte and word order put it.
func TestABitOfAWideIntegerIsWrittenWhereItsOrderPutsIt(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	h := opened(t, hostPort(addr))
	orders := []pb.ByteOrder{pb.ByteOrder_BIG, pb.ByteOrder_LITTLE}
	for _, w := range []pb.WireType{pb.WireType_INT16, pb.WireType_INT32, pb.WireType_UINT32} {
		bits := int32(32)
		if w == pb.WireType_INT16 {
			bits = 16
		}
		for _, bo := range orders {
			for _, wo := range orders {
				for n := range bits {
					copy(d.holding[29:31], []uint16{0, 0})
					it := bitOf(1, "holding-register:30", w, n)
					it.ByteOrder, it.WordOrder = bo, wo
					if st := hostWrite(t, h, set(it, true, true)); !st.GetOk() {
						t.Fatalf("%v %v/%v bit %d: %s", w, bo, wo, n, st.GetError())
					}
					res, err := h.Read(context.Background(), &pb.ReadBatch{ConnectionId: "plc1", Items: []*pb.Item{drv.BitsOf(it)}, TimeoutMs: 5000})
					if err != nil {
						t.Fatal(err)
					}
					if v, _ := drv.FromValue(res.GetValues()[0]); fmt.Sprint(v) != fmt.Sprint(uint64(1)<<n) {
						t.Fatalf("%v %v/%v bit %d: the integer is %v", w, bo, wo, n, v)
					}
				}
			}
		}
	}
}

// A device without Mask Write Register gets the register whole, and nothing at all where only the bit may be written.
func TestABitOnADeviceThatWritesRegistersWhole(t *testing.T) {
	for name, dev := range map[string]struct {
		cfg  []any
		made func(*device)
		cost []string // what learning it took
	}{
		"says so":      {nil, func(d *device) { d.noMask = true }, []string{"u1 fc22 19 &fff7 |0008"}},
		"set to do so": {[]any{"bitWrite", "read-modify-write"}, func(*device) {}, nil},
		"stays silent": {[]any{"timeoutMs", 200}, func(d *device) { d.muteMask = true }, []string{"u1 fc22 19 &fff7 |0008", "u1 fc22 19 &fff7 |0008"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, addr := serve(t, "tcp", nil, nil)
			dev.made(d)
			c := dialTo(t, TCP(), with(hostPort(addr), dev.cfg...))
			bit := bitOf(1, "holding-register:20", pb.WireType_BOOL, 3)
			var asked []string
			for range 3 { // a silent device is found out at its third write
				res, err := c.Write(context.Background(), []*pb.WriteItem{set(bit, true, true)})
				if err != nil {
					_ = c.Close()
					c = dialTo(t, TCP(), with(hostPort(addr), dev.cfg...))
					continue
				}
				if st := res[0]; st.GetOk() || st.GetCause().GetCode() != drv.CauseShared {
					t.Fatalf("written alone: %v", st)
				}
				break
			}
			if asked = d.requests(); !reflect.DeepEqual(asked, dev.cost) {
				t.Fatalf("written alone, the device was asked %v, want %v", asked, dev.cost)
			}
			res, err := c.Write(context.Background(), []*pb.WriteItem{set(bit, true, false)})
			if err != nil || !res[0].GetOk() {
				t.Fatalf("written whole: %v %v", res, err)
			}
			if asked = d.requests(); !reflect.DeepEqual(asked, []string{"u1 fc3 19+1", "u1 fc6 19+1"}) {
				t.Fatalf("written whole, the device was asked %v", asked)
			}
		})
	}
}

// A write called off while it waits for the line never reaches the device, the connection stays, and Settle answers
// once the write that was under way has ended.
func TestAWaitingWriteThatIsCalledOffIsNeverSent(t *testing.T) {
	d, addr := serve(t, "tcp", nil, nil)
	h := opened(t, hostPort(addr))
	hostWrite(t, h, set(item(1, "holding-register:51", pb.WireType_INT16), 1.0, false)) // the device has taken the connection
	d.requests()
	d.mu.Lock()
	d.slow, d.conns = 400*time.Millisecond, 0
	d.mu.Unlock()
	busy := make(chan struct{})
	go func() {
		_, _ = h.Read(context.Background(), &pb.ReadBatch{ConnectionId: "plc1", Items: []*pb.Item{item(9, "holding-register:1", pb.WireType_INT16)}, TimeoutMs: 5000})
		close(busy)
	}()
	time.Sleep(100 * time.Millisecond)
	for name, w := range map[string]*pb.WriteItem{
		"register": set(item(1, "holding-register:50", pb.WireType_INT16), 7.0, false),
		"bit":      set(bitOf(2, "holding-register:50", pb.WireType_INT16, 2), true, false),
	} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := h.Write(ctx, &pb.WriteBatch{ConnectionId: "plc1", Items: []*pb.WriteItem{w}, TimeoutMs: 5000})
			done <- err
		}()
		time.Sleep(50 * time.Millisecond)
		cancel()
		if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "plc1"}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s: a write that was called off went", name)
			}
		case <-time.After(20 * time.Millisecond):
			t.Fatalf("%s: Settle answered with the write still under way", name)
		}
	}
	<-busy
	time.Sleep(500 * time.Millisecond)
	d.mu.Lock()
	reqs, conns, reg := d.reqs, d.conns, d.holding[49]
	d.mu.Unlock()
	if !reflect.DeepEqual(reqs, []string{"u1 fc3 0+1"}) || conns != 0 || reg != 0 {
		t.Fatalf("the device was asked %v, on %d new connections; the register is %d", reqs, conns, reg)
	}
	// One that has left is waited for: Settle answers after it.
	went := make(chan time.Time, 1)
	go func() {
		hostWrite(t, h, set(item(1, "holding-register:50", pb.WireType_INT16), 7.0, false))
		went <- time.Now()
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "plc1"}); err != nil {
		t.Fatal(err)
	}
	settled := time.Now()
	if end := <-went; end.After(settled.Add(20 * time.Millisecond)) {
		t.Fatal("Settle answered before the write that had left was answered")
	}
	d.mu.Lock()
	reg = d.holding[49]
	d.mu.Unlock()
	if reg != 7 {
		t.Fatalf("the register is %d", reg)
	}
	// Called off once it has left, it may still act: it is under way until its time is up.
	ctx, cancel := context.WithCancel(context.Background())
	began := time.Now()
	go func() {
		_, _ = h.Write(ctx, &pb.WriteBatch{ConnectionId: "plc1", Items: []*pb.WriteItem{set(item(1, "holding-register:50", pb.WireType_INT16), 8.0, false)}, TimeoutMs: 700})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "plc1"}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < 650*time.Millisecond || took > 900*time.Millisecond {
		t.Fatalf("a write called off on its way was over after %s", took)
	}
}
