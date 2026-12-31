// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/virtual"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/cia402"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/lss"
	conode "github.com/otfabric/go-canopen/node"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/program"
	"github.com/otfabric/go-canopen/store"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// network is go-canbus's in-process virtual bus in place of the gateway's SocketCAN interface.
func network(t *testing.T, name string) *virtual.Bus {
	t.Helper()
	vb := virtual.New(virtual.Config{Name: name})
	t.Cleanup(func() { _ = vb.Close() })
	saved := canlink.Transports
	canlink.Transports.SocketCAN = func(_ string, frames string) (canbus.Transport, error) {
		if frames == "fd" {
			return vb.Open(virtual.WithFD())
		}
		return vb.Open()
	}
	canlink.Transports.Up = func(string) error { return nil }
	t.Cleanup(func() { canlink.Transports = saved })
	return vb
}

// device is go-canopen's own CANopen device (package node) on the virtual bus: the node the gateway is the master of.
func device(t *testing.T, vb *virtual.Bus, cfg od.Config, setup func(*od.Dictionary), opts ...conode.Option) *conode.Node {
	t.Helper()
	port, err := vb.Open(virtual.WithFD()) // classical frames, and CAN FD ones for a CANopen FD device
	if err != nil {
		t.Fatal(err)
	}
	b, err := canbus.NewBus(port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	d, err := od.Standard(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddObjects(d); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(d)
	}
	n, err := conode.New(b, d, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	return n
}

// mappable adds a variable a PDO can map.
func mappable(d *od.Dictionary, index uint16, name string, dt canopen.DataType, def any) {
	o := od.NewVar(index, name, dt, od.AccessRW, def)
	o.Subs[0].PDOMappable = true
	if err := d.Add(o); err != nil {
		panic(err)
	}
}

func dialGateway(t *testing.T, name, extra string) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := `{"interface":"` + name + `","timeoutMs":500,"nodeId":100` + extra + `}`
	c, err := (Protocol{}).Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial %s: %v", cfg, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

// eventually reads a point until it reads want (or fails after a few seconds).
func eventually(t *testing.T, c *conn, it *pb.Item, want any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got any
	for time.Now().Before(deadline) {
		if got = read(t, c, it)[0]; reflect.DeepEqual(got, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s reads %v (%T), want %v (%T)", it.Address, got, got, want, want)
}

func writeOK(t *testing.T, c *conn, it *pb.Item, x any) {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.ItemId, x, 0)}})
	if err != nil || !st[0].Ok {
		t.Fatalf("writing %v to %s: %v, %v", x, it.Address, st, err)
	}
}

func asJSON(t *testing.T, x any) map[string]any {
	t.Helper()
	s, ok := x.(string)
	if !ok {
		b, _ := json.Marshal(x)
		s = string(b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v is not a json object", x)
	}
	return m
}

func TestTheGatewayManagesTheLibrarysNode(t *testing.T) {
	vb := network(t, "canopen-master")
	c := dialGateway(t, "canopen-master", `,"boot":"start","heartbeatTimeoutMs":400,"syncPeriodMs":40,"syncOverflow":10,"sdoBlock":"auto"`)
	dev := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x00030191, VendorID: 0x4D2, ProductCode: 0x501, Revision: 0x10002, SerialNumber: 0x12345678,
		DeviceName: "go-canopen node", HeartbeatMs: 100, TPDOs: 2, RPDOs: 2, ErrorHistory: 4, Time: true}, func(d *od.Dictionary) {
		mappable(d, 0x2000, "Setpoint", canopen.Integer16, int64(-1234))
		mappable(d, 0x2001, "Status", canopen.Unsigned8, uint64(0xA5))
		_ = d.Add(od.NewVar(0x2010, "Clock", canopen.TimeOfDay, od.AccessRW, nil))
		_ = d.Add(od.NewVar(0x2020, "Blob", canopen.Domain, od.AccessRW, nil))
	}, conode.WithStore(store.NewMemory()))
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}

	// Boot "start": the gateway starts the node at its boot-up.
	eventually(t, c, item(1, "HEARTBEAT:5", pb.WireType_STRING), "OPERATIONAL")
	got := asJSON(t, read(t, c, item(1, "NODE:5", pb.WireType_JSON))[0])
	for end := time.Now().Add(5 * time.Second); got["state"] != "OPERATIONAL" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		got = asJSON(t, read(t, c, item(1, "NODE:5", pb.WireType_JSON))[0]) // the master hears the heartbeat on its own
	}
	if got["vendorId"] != float64(0x4D2) || got["serialNumber"] != float64(0x12345678) || got["deviceType"] != float64(0x30191) || got["state"] != "OPERATIONAL" || got["boot"] != "done" {
		t.Fatalf("NODE:5 %v", got)
	}
	if s := read(t, c, item(1, "NODE:5", pb.WireType_STRING))[0]; !strings.Contains(s.(string), "0x000004D2") && !strings.Contains(strings.ToUpper(s.(string)), "4D2") {
		t.Fatalf("NODE:5 as a string: %v", s)
	}
	writeOK(t, c, item(1, "NODE:5", pb.WireType_STRING), "STORE_COMMUNICATION")

	// EMCY: the node's emergency is its EMCY points' value.
	if err := dev.EMCY().Raise(context.Background(), 0x3210, emcy.ErrorRegister(0x04), [5]byte{1, 2, 3, 4, 5}); err != nil {
		t.Fatal(err)
	}
	eventually(t, c, item(1, "EMCY:5", pb.WireType_UINT16), uint64(0x3210))
	e := asJSON(t, read(t, c, item(1, "EMCY", pb.WireType_JSON))[0])
	if e["node"] != float64(5) || e["data"] != "0102030405" || e["text"] == "" {
		t.Fatalf("EMCY %v", e)
	}

	// SYNC: the gateway produces it, the counter runs 1 to 10.
	for range 3 {
		n := read(t, c, item(1, "SYNC", pb.WireType_UINT8))[0]
		if v, ok := n.(uint64); !ok || v < 1 || v > 10 {
			t.Fatalf("SYNC %v", n)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// TIME: written, it goes out and reads back.
	at := time.Date(2026, 3, 4, 5, 6, 7, 890e6, time.UTC)
	writeOK(t, c, item(1, "TIME", pb.WireType_INT64), at.UnixMilli())
	eventually(t, c, item(1, "TIME", pb.WireType_DATETIME), "2026-03-04T05:06:07.89Z")

	// TIME_OF_DAY and DOMAIN over SDO (block transfer for the large one).
	writeOK(t, c, item(1, "SDO:5:0x2010/0:TIME_OF_DAY", pb.WireType_INT64), at.UnixMilli())
	eventually(t, c, item(1, "SDO:5:0x2010/0:TIME_OF_DAY", pb.WireType_STRING), "2026-03-04T05:06:07.89Z")
	blob := bytes.Repeat([]byte("block transfer "), 200)
	writeOK(t, c, item(1, "SDO:5:0x2020/0:RECORD", pb.WireType_BYTES), blob)
	if got := read(t, c, item(1, "SDO:5:0x2020/0:RECORD", pb.WireType_BYTES))[0]; !bytes.Equal(got.([]byte), blob) {
		t.Fatalf("the DOMAIN read back %d bytes", len(got.([]byte)))
	}
	if st := c.m.Stats(); st.SDO == nil {
		t.Log("no SDO statistics")
	}

	// PDO configuration over SDO, then values by the objects the PDOs map.
	tpdo := map[string]any{"cobId": float64(0x185), "transmissionType": 254.0, "eventTimer": 30.0, "mapping": []any{"0x2000/0:16", "0x2001/0:8"}}
	writeOK(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON), tpdo)
	cfg := asJSON(t, read(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON))[0])
	if cfg["cobId"] != float64(0x185) || cfg["eventTimer"] != float64(30) || !reflect.DeepEqual(cfg["mapping"], []any{"0x2000/0:16", "0x2001/0:8"}) {
		t.Fatalf("TPDO1's configuration %v", cfg)
	}
	eventually(t, c, item(1, "TRANSMIT_PDO_1:5:0x2001/0:UNSIGNED8", pb.WireType_UINT8), uint64(0xA5))
	eventually(t, c, item(2, "TRANSMIT_PDO_1:5:0x2000/0:INTEGER16", pb.WireType_INT16), int64(-1234))
	writeOK(t, c, item(1, "RECEIVE_PDO_2:5:CONFIG", pb.WireType_JSON), map[string]any{"cobId": float64(0x305), "transmissionType": 255.0, "mapping": []any{"0x2001/0:8", "0x2000/0:16"}})
	writeOK(t, c, item(1, "RECEIVE_PDO_2:5:0x2000/0:INTEGER16", pb.WireType_INT16), int64(-7))
	until(t, "the RPDO's value in the node", func() bool { v, _ := dev.Dictionary().GetValue(0x2000, 0); return v == int64(-7) })
	if v, _ := dev.Dictionary().GetValue(0x2001, 0); v != uint64(0xA5) {
		t.Fatalf("the RPDO's other object became %v", v)
	}

	// Heartbeat supervision: the node gone, its heartbeat point reads bad.
	_ = dev.Close()
	eventually(t, c, item(1, "HEARTBEAT:5", pb.WireType_STRING), uint32(drv.QualityBad))
}

func TestNodeGuardingAndNmt(t *testing.T) {
	vb := network(t, "canopen-guard")
	c := dialGateway(t, "canopen-guard", `,"guardTimeMs":50,"lifeTimeFactor":3`)
	dev := device(t, vb, od.Config{NodeID: 6, DeviceType: 0x191, NodeGuarding: true}, nil)
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, c, item(1, "GUARD:6", pb.WireType_STRING), "PRE_OPERATIONAL")
	writeOK(t, c, item(1, "NMT:6", pb.WireType_STRING), "START")
	eventually(t, c, item(1, "GUARD:6", pb.WireType_STRING), "OPERATIONAL")
	if got := read(t, c, item(1, "NMT:6", pb.WireType_STRING))[0]; got != "START" {
		t.Fatalf("NMT:6 reads %v", got)
	}
	_ = dev.Close()
	eventually(t, c, item(1, "GUARD:6", pb.WireType_STRING), uint32(drv.QualityBad))
}

func TestLayerSettingServices(t *testing.T) {
	vb := network(t, "canopen-lss")
	saved := fastscanWindow
	fastscanWindow = 5 * time.Millisecond
	t.Cleanup(func() { fastscanWindow = saved })
	c := dialGateway(t, "canopen-lss", "")
	addr := lss.Address{Vendor: 0x4D2, Product: 0x501, Revision: 2, Serial: 0x77}
	dev := device(t, vb, od.Config{NodeID: lss.Unconfigured, DeviceType: 0x191, VendorID: addr.Vendor, ProductCode: addr.Product, Revision: addr.Revision,
		SerialNumber: addr.Serial}, nil, conode.WithLSS(lss.WithBitTimingHandler(func(uint8, lss.BitTiming) error { return nil })), conode.WithStore(store.NewMemory()))
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	if n := read(t, c, item(1, "LSS:UNCONFIGURED", pb.WireType_UINT8))[0]; n != uint64(1) {
		t.Fatalf("LSS:UNCONFIGURED %v", n)
	}
	writeOK(t, c, item(1, "LSS:ASSIGN", pb.WireType_UINT8), uint64(20))
	until(t, "the assigned node-ID", func() bool { return dev.NodeID() == 20 })
	if a, _ := json.Marshal(read(t, c, item(1, "LSS:ASSIGN", pb.WireType_JSON))[0]); !strings.Contains(string(a), `"nodeId":20`) {
		t.Fatalf("LSS:ASSIGN %v", a)
	}
	at := "LSS:" + lssText(addr) + ":NODE_ID"
	eventually(t, c, item(1, at, pb.WireType_UINT8), uint64(20))
	writeOK(t, c, item(1, "LSS:"+lssText(addr)+":BIT_TIMING", pb.WireType_UINT16), uint64(250))
	if st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(1, "LSS:"+lssText(addr)+":BIT_TIMING", pb.WireType_UINT16),
		Value: drv.ToValue(1, uint64(300), 0)}}); st[0].Ok {
		t.Fatal("300 kbit/s was set")
	}
}

func TestCia402Drive(t *testing.T) {
	vb := network(t, "canopen-drive")
	c := dialGateway(t, "canopen-drive", "")
	dev := device(t, vb, od.Config{NodeID: 7, DeviceType: 0x00020192, ErrorHistory: 4}, nil, conode.WithDrive(cia402.DriveConfig{}, 2*time.Millisecond))
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	writeOK(t, c, item(1, "NMT:7", pb.WireType_STRING), "START")
	writeOK(t, c, item(1, "DRIVE:7:MODE", pb.WireType_STRING), "PP")
	writeOK(t, c, item(1, "DRIVE:7:STATE", pb.WireType_STRING), "ENABLE")
	eventually(t, c, item(1, "DRIVE:7:STATE", pb.WireType_STRING), "OPERATION_ENABLED")
	eventually(t, c, item(1, "DRIVE:7:MODE", pb.WireType_STRING), "PP")
	writeOK(t, c, item(1, "DRIVE:7:POSITION", pb.WireType_INT32), int64(1000))
	eventually(t, c, item(1, "DRIVE:7:POSITION", pb.WireType_INT32), int64(1000))
	writeOK(t, c, item(1, "DRIVE:7:HALT", pb.WireType_BOOL), true)
	eventually(t, c, item(1, "DRIVE:7:HALT", pb.WireType_BOOL), true)
	writeOK(t, c, item(1, "DRIVE:7:STATE", pb.WireType_STRING), "DISABLE")
	eventually(t, c, item(1, "DRIVE:7:STATE", pb.WireType_UINT8), uint64(cia402.SwitchOnDisabled))
	if f := read(t, c, item(1, "DRIVE:7:FAULT", pb.WireType_UINT16))[0]; f != uint64(0) {
		t.Fatalf("DRIVE:7:FAULT %v", f)
	}
}

type flash struct{ image atomic.Value }

func (f *flash) Control(uint8, program.Command) error { return nil }
func (f *flash) Download(_ uint8, data []byte) error {
	f.image.Store(bytes.Clone(data))
	return nil
}
func (f *flash) Identification(uint8) uint32 { return 0x1234 }

func TestProgramDownload(t *testing.T) {
	vb := network(t, "canopen-program")
	c := dialGateway(t, "canopen-program", `,"sdoBlock":"auto"`)
	f := &flash{}
	dev := device(t, vb, od.Config{NodeID: 8, DeviceType: 0x191}, nil, conode.WithProgram(program.Config{Handler: f}))
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	image := bytes.Repeat([]byte{0xC0, 0xDE}, 1500)
	writeOK(t, c, &pb.Item{ItemId: 1, Address: "PROGRAM:8", WireType: pb.WireType_BYTES, BitIndex: -1}, image)
	if got, _ := f.image.Load().([]byte); !bytes.Equal(got, image) {
		t.Fatalf("the node flashed %d bytes", len(got))
	}
	if v := read(t, c, &pb.Item{ItemId: 1, Address: "PROGRAM:8", WireType: pb.WireType_BYTES, BitIndex: -1})[0]; v != uint32(drv.QualityBad) {
		t.Fatalf("a program read %v", v)
	}
}

func TestCanopenFD(t *testing.T) {
	vb := network(t, "canopen-fd")
	c := dialGateway(t, "canopen-fd", `,"fd":true,"brs":true`)
	dev := device(t, vb, od.Config{NodeID: 9, DeviceType: 0x191, VendorID: 0x4D2, TPDOs: 1, RPDOs: 1, MappingEntries: 16}, func(d *od.Dictionary) {
		for i := range 10 {
			mappable(d, uint16(0x2000+i), "Value", canopen.Unsigned32, uint64(1000+i))
		}
	}, conode.WithFD(true))
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, c, item(1, "SDO:9:0x1018/1:UNSIGNED32", pb.WireType_UINT32), uint64(0x4D2)) // over the USDO
	writeOK(t, c, item(1, "NMT:9", pb.WireType_STRING), "START")
	var mapping []any
	for i := range 10 {
		mapping = append(mapping, fmt.Sprintf("0x%04X/0:32", 0x2000+i))
	}
	writeOK(t, c, item(1, "TRANSMIT_PDO_1:9:CONFIG", pb.WireType_JSON), map[string]any{"cobId": float64(0x189), "transmissionType": 254.0, "eventTimer": 20.0, "mapping": mapping})
	eventually(t, c, item(1, "TRANSMIT_PDO_1:9:0x2009/0:UNSIGNED32", pb.WireType_UINT32), uint64(1009))
	eventually(t, c, item(2, "TRANSMIT_PDO_1:9:36:UNSIGNED32", pb.WireType_UINT32), uint64(1009)) // byte 36: past a classical PDO
	if err := dev.EMCY().Raise(context.Background(), 0x5000, emcy.ErrorRegister(0x01), [5]byte{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, c, item(1, "EMCY:9", pb.WireType_UINT16), uint64(0x5000))

	// Every node at once by one USDO request (0: broadcast; 128 to 255 a group).
	if got := read(t, c, item(1, "SDO:0:0x1018/1:UNSIGNED32", pb.WireType_JSON))[0]; !reflect.DeepEqual(got, map[string]any{"9": float64(0x4D2)}) {
		t.Fatalf("SDO:0 read %v", got)
	}
	writeOK(t, c, item(1, "SDO:0:0x2003/0:UNSIGNED32", pb.WireType_JSON), float64(77))
	until(t, "the broadcast write", func() bool { v, _ := dev.Dictionary().GetValue(0x2003, 0); return v == uint64(77) })
}

// until waits for ok (or fails after a few seconds).
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not after 5 s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
