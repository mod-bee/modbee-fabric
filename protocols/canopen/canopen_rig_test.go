// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// The CANopen driver against the rig's node (edge/rig/can/canopen_node.py, node-ID 5 on vcan0, started by the CAN
// rig's container):
//
//	docker run -d --name modbee-edge-rig-can-manual --log-opt max-size=10m --log-opt max-file=2 --privileged --network host -v /lib/modules:/lib/modules:ro modbee-rig-can:g0
//	go test -tags rig ./internal/canopen/ -v
package canopen

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func rigDial(t *testing.T) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"interface":"vcan0","timeoutMs":1000,"nodeId":100,"heartbeat":true}`)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func write(t *testing.T, c *conn, it *pb.Item, x any) *pb.WriteStatus {
	t.Helper()
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.ItemId, x, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func TestRigReadsTheNodesObjectsPdosAndHeartbeat(t *testing.T) {
	c := rigDial(t)
	if id, err := c.Identity(context.Background()); err != nil || id == "" {
		t.Fatalf("identity %q, %v", id, err)
	}
	got := read(t, c,
		item(1, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32),
		item(2, "SDO:5:0x1018/4:UNSIGNED32", pb.WireType_UINT32),
		item(3, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_STRING),
		item(4, "SDO:5:0x1000/0:UNSIGNED32", pb.WireType_UINT32),
		item(5, "SDO:5:0x2001/0:REAL32", pb.WireType_FLOAT32),
		item(6, "SDO:5:0x2004/0:INTEGER64", pb.WireType_INT64),
		item(7, "SDO:5:0x2005/0:BOOLEAN", pb.WireType_BOOL),
		item(8, "TRANSMIT_PDO_3:5:REAL32", pb.WireType_FLOAT32),
		item(9, "HEARTBEAT:5", pb.WireType_JSON),
		item(10, "HEARTBEAT:5", pb.WireType_STRING),
	)
	want := []any{uint64(0x4D2), uint64(0x12345678), "ModBee CANopen rig node", uint64(0x00030191), 12.5, int64(-1234567890123), true,
		12.5, map[string]any{"state": float64(5), "node": float64(5)}, "OPERATIONAL"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read %v\nwant %v", got, want)
	}
	if v := read(t, c, item(1, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16))[0]; v == nil {
		t.Fatal("TPDO1 (the counter) did not come")
	}
	// TPDO1 maps four objects: each read from its own byte (and bit).
	got = read(t, c,
		item(1, "TRANSMIT_PDO_1:5:2:INTEGER16", pb.WireType_INT16),
		item(2, "TRANSMIT_PDO_1:5:4:UNSIGNED8", pb.WireType_UINT8),
		item(3, "TRANSMIT_PDO_1:5:4.2:BOOLEAN", pb.WireType_BOOL),
		item(4, "TRANSMIT_PDO_1:5:4.1:BOOLEAN", pb.WireType_BOOL),
		item(5, "TRANSMIT_PDO_1:5:5:INTEGER24", pb.WireType_INT32),
		item(6, "SDO:5:0x2102/0:INTEGER24", pb.WireType_INT32),
	)
	if want := []any{int64(-1234), uint64(0xA5), true, false, int64(-100000), int64(-100000)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TPDO1's objects %v, want %v", got, want)
	}
}

// What the node refuses is that point's bad quality, with the abort's reason; the connection stays.
func TestRigAbortsAreThePointsNotTheLinks(t *testing.T) {
	c := rigDial(t)
	got := read(t, c,
		item(1, "SDO:5:0x3000/0:UNSIGNED8", pb.WireType_UINT8),   // no such object
		item(2, "SDO:5:0x1018/9:UNSIGNED32", pb.WireType_UINT32), // no such sub-index
		item(3, "SDO:5:0x2006/0:UNSIGNED16", pb.WireType_UINT16), // write-only
		item(4, "SDO:9:0x1018/1:UNSIGNED32", pb.WireType_UINT32), // no node 9
		item(5, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32),
	)
	bad := uint32(drv.QualityBad)
	if !reflect.DeepEqual(got, []any{bad, bad, bad, bad, uint64(0x4D2)}) {
		t.Fatalf("read %v", got)
	}
	if st := write(t, c, item(1, "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32), uint64(1)); st.Ok || st.Error == "" {
		t.Fatalf("a read-only object was written: %v", st)
	}
	if st := write(t, c, item(1, "SDO:5:0x2006/0:UNSIGNED16", pb.WireType_UINT16), uint64(7)); !st.Ok {
		t.Fatalf("the write-only object: %v", st)
	}
}

func TestRigWritesExpeditedAndSegmented(t *testing.T) {
	c := rigDial(t)
	text := "a value long enough for four download segments"
	cases := []struct {
		it      *pb.Item
		x, back any
	}{
		{item(1, "SDO:5:0x2000/0:INTEGER16", pb.WireType_INT16), int64(-300), int64(-300)},
		{item(2, "SDO:5:0x2001/0:REAL32", pb.WireType_FLOAT32), 42.5, 42.5},
		{item(3, "SDO:5:0x2002/0:VISIBLE_STRING", pb.WireType_STRING), text, text},
		{item(4, "SDO:5:0x2003/0:UNSIGNED32", pb.WireType_UINT32), uint64(0x01020304), uint64(0x01020304)},
		{item(5, "SDO:5:0x2004/0:INTEGER64", pb.WireType_INT64), int64(-42), int64(-42)},
		{item(6, "SDO:5:0x2005/0:BOOLEAN", pb.WireType_BOOL), false, false},
		{item(7, "SDO:5:0x1017/0:UNSIGNED16", pb.WireType_UINT16), uint64(500), uint64(500)},
	}
	for _, k := range cases {
		if st := write(t, c, k.it, k.x); !st.Ok {
			t.Fatalf("%s: %v", k.it.Address, st)
		}
		if got := read(t, c, k.it)[0]; !reflect.DeepEqual(got, k.back) {
			t.Fatalf("%s read back %v, want %v", k.it.Address, got, k.back)
		}
	}
	// A string longer than the object takes: aborted 0x06070012, so refused.
	if st := write(t, c, item(1, "SDO:5:0x2002/0:VISIBLE_STRING", pb.WireType_STRING), strings.Repeat("x", 80)); st.Ok {
		t.Fatal("80 bytes went into a 64-byte string")
	}
	// The node's defaults again (NMT reset node), for the next test.
	if st := write(t, c, item(1, "NMT:5", pb.WireType_STRING), "RESET_NODE"); !st.Ok {
		t.Fatalf("reset: %v", st)
	}
	time.Sleep(300 * time.Millisecond)
}

// RPDO1 sets the node's output 0x6200/1, which its TPDO2 sends back; NMT stop silences its PDOs and shows in its
// heartbeat; start brings them back.
func TestRigPdosAndNmtDriveTheNode(t *testing.T) {
	c := rigDial(t)
	if st := write(t, c, item(1, "RECEIVE_PDO_1:5:UNSIGNED16", pb.WireType_UINT16), uint64(4242)); !st.Ok {
		t.Fatalf("RPDO1: %v", st)
	}
	echo := item(2, "TRANSMIT_PDO_2:5:UNSIGNED16", pb.WireType_UINT16)
	waitFor(t, "TPDO2 echoing 4242", func() bool { return reflect.DeepEqual(read(t, c, echo)[0], uint64(4242)) })
	if got := read(t, c, item(3, "SDO:5:0x6200/1:UNSIGNED16", pb.WireType_UINT16))[0]; got != uint64(4242) {
		t.Fatalf("0x6200/1 is %v", got)
	}
	// RPDO1's byte 2 is 0x6200/2: written alone, its bytes 0-1 stay as last sent, so 0x6200/1 keeps 4242.
	if st := write(t, c, item(1, "RECEIVE_PDO_1:5:2:UNSIGNED8", pb.WireType_UINT8), uint64(7)); !st.Ok {
		t.Fatalf("RPDO1 byte 2: %v", st)
	}
	waitFor(t, "0x6200/2 = 7", func() bool {
		return reflect.DeepEqual(read(t, c, item(3, "SDO:5:0x6200/2:UNSIGNED8", pb.WireType_UINT8))[0], uint64(7))
	})
	if got := read(t, c, item(3, "SDO:5:0x6200/1:UNSIGNED16", pb.WireType_UINT16), item(4, "TRANSMIT_PDO_2:5:2:UNSIGNED8", pb.WireType_UINT8)); !reflect.DeepEqual(got, []any{uint64(4242), uint64(7)}) {
		t.Fatalf("after writing byte 2: 0x6200/1 and TPDO2's byte 2 are %v", got)
	}

	vals := make(chan *pb.Value, 256)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{
		item(10, "HEARTBEAT:5", pb.WireType_STRING),
		item(11, "TRANSMIT_PDO_1:5:UNSIGNED16", pb.WireType_UINT16),
	}, 100, func(v []*pb.Value) {
		for _, x := range v {
			vals <- x
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if st := write(t, c, item(4, "NMT:5", pb.WireType_STRING), "STOP"); !st.Ok {
		t.Fatalf("stop: %v", st)
	}
	heartbeat := func(want string) {
		deadline := time.After(3 * time.Second)
		for {
			select {
			case v := <-vals:
				if x, _ := drv.FromValue(v); v.GetItemId() == 10 && x == want {
					return
				}
			case <-deadline:
				t.Fatalf("the heartbeat never said %s", want)
			}
		}
	}
	heartbeat("STOPPED")
	for len(vals) > 0 {
		<-vals
	}
	time.Sleep(500 * time.Millisecond) // a stopped node sends no PDO
	for len(vals) > 0 {
		if v := <-vals; v.GetItemId() == 11 {
			t.Fatal("a TPDO came from a stopped node")
		}
	}
	if st := write(t, c, item(4, "NMT", pb.WireType_UINT8), uint64(1)); !st.Ok { // start every node
		t.Fatalf("start: %v", st)
	}
	heartbeat("OPERATIONAL")
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func rigDialWith(t *testing.T, extra string) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"interface":"vcan0","timeoutMs":1000,"nodeId":100`+extra+`}`)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func TestRigEmergenciesSyncTimeAndGuarding(t *testing.T) {
	c := rigDialWith(t, `,"syncPeriodMs":50,"syncOverflow":240,"guardTimeMs":100`)
	waitFor(t, "an EMCY 0x1000", func() bool {
		return reflect.DeepEqual(read(t, c, item(1, "EMCY:5", pb.WireType_UINT16))[0], uint64(0x1000))
	})
	if st := write(t, c, item(2, "SDO:5:0x2007/0:UNSIGNED16", pb.WireType_UINT16), uint64(0x2310)); !st.Ok {
		t.Fatalf("0x2007: %v", st)
	}
	waitFor(t, "an EMCY 0x2310", func() bool {
		return reflect.DeepEqual(read(t, c, item(1, "EMCY:5", pb.WireType_STRING))[0], "current, device output side (0x2310)")
	})
	if st := write(t, c, item(2, "SDO:5:0x2007/0:UNSIGNED16", pb.WireType_UINT16), uint64(0x1000)); !st.Ok {
		t.Fatalf("0x2007: %v", st)
	}

	// The gateway's SYNC: the node counts it into 0x2012 and sends TPDO4 at each.
	waitFor(t, "TPDO4 with the SYNC counter", func() bool {
		v, ok := read(t, c, item(3, "TRANSMIT_PDO_4:5:0x2012/0:UNSIGNED8", pb.WireType_UINT8))[0].(uint64)
		return ok && v >= 1 && v <= 240
	})
	if v, ok := read(t, c, item(4, "SYNC", pb.WireType_UINT8))[0].(uint64); !ok || v < 1 || v > 240 {
		t.Fatalf("SYNC %v", v)
	}

	// TIME: the node keeps the last one it received in 0x2011.
	at := time.Date(2026, 11, 19, 10, 20, 30, 456e6, time.UTC)
	if st := write(t, c, item(5, "TIME", pb.WireType_INT64), at.UnixMilli()); !st.Ok {
		t.Fatalf("TIME: %v", st)
	}
	waitFor(t, "the node's TIME", func() bool {
		return reflect.DeepEqual(read(t, c, item(6, "SDO:5:0x2011/0:TIME_OF_DAY", pb.WireType_DATETIME))[0], "2026-11-19T10:20:30.456Z")
	})

	waitFor(t, "node guarding", func() bool {
		return reflect.DeepEqual(read(t, c, item(7, "GUARD:5", pb.WireType_STRING))[0], "OPERATIONAL")
	})
}

func TestRigPdoConfigurationAndBlockTransfer(t *testing.T) {
	c := rigDialWith(t, `,"sdoBlock":"always"`)
	t.Cleanup(func() { write(t, c, item(9, "NMT:5", pb.WireType_STRING), "RESET_NODE") })
	cfg := read(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON))[0]
	if got, _ := json.Marshal(cfg); !strings.Contains(string(got), `"mapping":["0x2100/0:16","0x2000/0:16","0x2101/0:8","0x2102/0:24"]`) {
		t.Fatalf("TPDO1: %s", got)
	}
	// TPDO2 remapped: 0x6200/2 first; the object points follow the mapping.
	if st := write(t, c, item(2, "SDO:5:0x6200/2:UNSIGNED8", pb.WireType_UINT8), uint64(9)); !st.Ok {
		t.Fatalf("0x6200/2: %v", st)
	}
	if st := write(t, c, item(3, "TRANSMIT_PDO_2:5:CONFIG", pb.WireType_JSON), map[string]any{"mapping": []any{"0x6200/2:8", "0x6200/1:16"}}); !st.Ok {
		t.Fatalf("TPDO2's mapping: %v", st)
	}
	waitFor(t, "byte 0 of TPDO2 is 0x6200/2", func() bool {
		return reflect.DeepEqual(read(t, c, item(4, "TRANSMIT_PDO_2:5:0:UNSIGNED8", pb.WireType_UINT8))[0], uint64(9))
	})
	if got := read(t, c, item(5, "TRANSMIT_PDO_2:5:0x6200/2:UNSIGNED8", pb.WireType_UINT8))[0]; got != uint64(9) {
		t.Fatalf("0x6200/2 by the mapping: %v", got)
	}
	// An RPDO written by object: the node's other object keeps its value.
	if st := write(t, c, item(6, "RECEIVE_PDO_1:5:0x6200/1:UNSIGNED16", pb.WireType_UINT16), uint64(321)); !st.Ok {
		t.Fatalf("RPDO1 0x6200/1: %v", st)
	}
	waitFor(t, "0x6200/1 = 321", func() bool {
		return reflect.DeepEqual(read(t, c, item(7, "SDO:5:0x6200/1:UNSIGNED16", pb.WireType_UINT16))[0], uint64(321))
	})
	if got := read(t, c, item(8, "SDO:5:0x6200/2:UNSIGNED8", pb.WireType_UINT8))[0]; got != uint64(9) {
		t.Fatalf("0x6200/2 after the RPDO: %v", got)
	}
	// Block transfer both ways (CRC checked by the node).
	blob := make([]byte, 700)
	for i := range blob {
		blob[i] = byte(i * 13)
	}
	if st := write(t, c, item(10, "SDO:5:0x2008/0:OCTET_STRING", pb.WireType_BYTES), blob); !st.Ok {
		t.Fatalf("block download: %v", st)
	}
	if got := read(t, c, item(11, "SDO:5:0x2008/0:OCTET_STRING", pb.WireType_BYTES))[0]; !reflect.DeepEqual(got, blob) {
		t.Fatalf("block upload: %d bytes", len(got.([]byte)))
	}
}

func TestRigNodeLssBrowseAndDiscover(t *testing.T) {
	c := rigDial(t)
	node := read(t, c, item(1, "NODE:5", pb.WireType_JSON))[0]
	if got, _ := json.Marshal(node); !strings.Contains(string(got), `"serialNumber":305419896`) {
		t.Fatalf("NODE:5 %s", got)
	}
	if got := read(t, c, item(2, "LSS:0x4D2.0x501.0x10002.0x12345678:NODE_ID", pb.WireType_UINT8))[0]; got != uint64(5) {
		t.Fatalf("the LSS node-ID: %v", got)
	}
	if got := read(t, c, item(3, "LSS:UNCONFIGURED", pb.WireType_UINT8))[0]; got != uint64(0) {
		t.Fatalf("unconfigured devices: %v", got)
	}
	var nodes []string
	if err := c.Browse(context.Background(), &pb.BrowseRequest{Depth: 3, Limit: 500}, func(n *pb.BrowseNode) error {
		nodes = append(nodes, n.Address)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NODE:5", "SDO:5:0x1008/0:VISIBLE_STRING", "TRANSMIT_PDO_1:5:CONFIG", "TRANSMIT_PDO_1:5:0x2101/0:UNSIGNED8"} {
		if !slices.Contains(nodes, want) {
			t.Fatalf("browse has no %s: %v", want, nodes)
		}
	}
	var found []*pb.DiscoveredDevice
	if err := (Protocol{}).Discover(context.Background(), &pb.DiscoverRequest{ConfigJson: `{"interface":"vcan0"}`, TimeoutMs: 3000}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	}); err != nil || len(found) != 1 || found[0].DescriptionKey != "Nodes {nodes} (vendor/product)" || found[0].DescriptionValues["nodes"] != "5 (0x4D2/0x501)" {
		t.Fatalf("discovered %v, %v", found, err)
	}
}
