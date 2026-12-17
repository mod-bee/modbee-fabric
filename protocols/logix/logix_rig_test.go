// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// The driver against the rig's EtherNet/IP targets (edge/rig/docker-compose.yml): OpENer, an independent adapter,
// for CIP attributes and Class 1 I/O (exclusive owner, input only, listen only by multicast), and OpENer and
// go-ethernetip's target found by a subnet broadcast; libplctag's ab_server, a Logix controller without
// Read_Modify_Write_Tag, for a bit written with its whole integer.
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d eip eip-emu eip-opener
//	go test -tags rig ./internal/logix/ -run Rig -v
package logix

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	rigEmu    = "172.30.77.40"
	rigOpENer = "172.30.77.41"
	rigAB     = "172.30.77.13"
)

// A bit of a DINT on a controller that has no Read_Modify_Write_Tag (ab_server answers it 0x08): written with the
// whole integer, the others of its bits as they were.
func TestRigBitWithoutReadModifyWrite(t *testing.T) {
	c := rigDial(t, map[string]any{"host": rigAB, "path": "1,0"})
	whole := item(1, "Counts[21]", pb.WireType_INT32, 1)
	if e := write(t, c, whole, int64(0x0F0F)); e != "" {
		t.Fatal(e)
	}
	bit := &pb.Item{ItemId: 2, Address: "Counts[21]", WireType: pb.WireType_BOOL, Count: 1, BitIndex: 4}
	for _, step := range []struct {
		on   bool
		want string
	}{{true, `[3871,true]`}, {false, `[3855,false]`}, {true, `[3871,true]`}} {
		if e := write(t, c, bit, step.on); e != "" {
			t.Fatal(e)
		}
		if got := show(read(t, c, whole, bit)); got != step.want {
			t.Fatalf("bit 4 %v: %s, want %s", step.on, got, step.want)
		}
	}
}

func rigDial(t *testing.T, cfg map[string]any) drv.Conn {
	t.Helper()
	cfg["timeoutMs"] = 3000
	js, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, string(js))
	if err != nil {
		t.Fatalf("dial %s: %v", js, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestRigOpENerAttributes(t *testing.T) {
	for _, m := range []string{"connected", "unconnected"} {
		c := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "messaging": m})
		got := read(t, c, item(1, "@1/1/7", pb.WireType_STRING, 1), item(2, "@1/1/1", pb.WireType_UINT16, 1), item(3, "@1/1/3", pb.WireType_UINT16, 1))
		if show(got) != `["OpENer PC",1,65001]` {
			t.Fatalf("%s: identity %s", m, show(got))
		}
		if e := write(t, c, item(4, "@4/150/3", pb.WireType_BYTES, 32), []byte(strings.Repeat("Z", 32))); e != "" {
			t.Fatal(e)
		}
		if got := read(t, c, item(5, "@4/100/3", pb.WireType_BYTES, 32)); show(got) != show([]any{[]byte(strings.Repeat("Z", 32))}) {
			t.Fatalf("%s: the echoed assembly %s", m, show(got))
		}
	}
}

// waitFor reads items until they show want, for at most a few seconds.
func waitFor(t *testing.T, c drv.Conn, want string, its ...*pb.Item) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		vals, err := c.Read(context.Background(), its)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]any, len(vals))
		for i, v := range vals {
			got[i], _ = drv.FromValue(v)
			if v.GetQuality() != drv.QualityGood {
				got[i] = v.GetQuality()
			}
		}
		if show(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("read %s, want %s", show(got), want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestRigOpENerIO(t *testing.T) {
	owner := map[string]any{"host": rigOpENer, "controller": "device", "io": "exclusive-owner", "inputInstance": 100, "inputSize": 32,
		"outputInstance": 150, "outputSize": 32, "configInstance": 151, "rpiMs": 20, "multicast": true}
	c := rigDial(t, owner)
	if e := write(t, c, item(1, "O:0", pb.WireType_UINT32, 1), uint64(0xC0FFEE)); e != "" {
		t.Fatal(e)
	}
	if e := write(t, c, item(2, "O:31.7", pb.WireType_BOOL, 1), true); e != "" {
		t.Fatal(e)
	}
	waitFor(t, c, `[12648430,true]`, item(3, "I:0", pb.WireType_UINT32, 1), item(4, "I:31.7", pb.WireType_BOOL, 1))
	// A second scanner listens to the owner's multicast inputs.
	lo := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "io": "listen-only", "inputInstance": 100, "inputSize": 32,
		"outputInstance": 153, "configInstance": 151, "rpiMs": 20})
	waitFor(t, lo, `[12648430]`, item(5, "I:0", pb.WireType_UINT32, 1))
	if id, _ := lo.Identity(context.Background()); !strings.Contains(id, "multicast") {
		t.Fatalf("listen only: %s", id)
	}
}

func TestRigOpENerInputOnly(t *testing.T) {
	c := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "io": "input-only", "inputInstance": 100, "inputSize": 32,
		"outputInstance": 152, "configInstance": 151, "rpiMs": 20})
	deadline := time.Now().Add(8 * time.Second)
	for {
		vals, err := c.Read(context.Background(), []*pb.Item{item(2, "I:0", pb.WireType_BYTES, 32)})
		if err != nil {
			t.Fatal(err)
		}
		if vals[0].GetQuality() == drv.QualityGood {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("input only: quality %d", vals[0].GetQuality())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestRigDiscoverBySubnetBroadcast(t *testing.T) {
	var found []*pb.DiscoveredDevice
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := New().Discover(ctx, &pb.DiscoverRequest{ConfigJson: `{"address":"172.30.77.255"}`}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		`{"controller":"logix","host":"172.30.77.40","path":"1,0","port":44818}`: "",
		`{"controller":"device","host":"172.30.77.41","port":44818}`:             "",
	}
	for _, d := range found {
		delete(want, d.GetConfigJson())
	}
	if len(want) > 0 {
		t.Fatalf("not found: %v (found %v)", want, found)
	}
}

func TestRigOpENerEDS(t *testing.T) {
	text := openerEDS(t)
	c := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "eds": text, "io": "exclusive-owner"})
	if e := write(t, c, item(1, "O:0", pb.WireType_UINT16, 1), uint64(2026)); e != "" {
		t.Fatal(e)
	}
	waitFor(t, c, `[2026]`, item(2, "I:0", pb.WireType_UINT16, 1))
	// The configuration data the EDS's parameter defaults make, as OpENer took it with the connection.
	waitFor(t, c, `[[220,5,1,0,251,255,255,255,0,0],1,65001]`, item(3, "@4/151/3", pb.WireType_UINT8, 10),
		item(4, "@Param2", pb.WireType_UINT16, 1), item(5, "@Param3", pb.WireType_UINT16, 1))
	for _, w := range []struct {
		a string
		w pb.WireType
		v uint64
	}{{"@Param8", pb.WireType_UINT16, 300}, {"@Param9", pb.WireType_UINT8, 40}, {"@Param8", pb.WireType_UINT16, 120}, {"@Param9", pb.WireType_UINT8, 55}} {
		if e := write(t, c, item(6, w.a, w.w, 1), w.v); e != "" {
			t.Fatalf("%s ← %d: %s", w.a, w.v, e)
		}
		waitFor(t, c, show([]any{w.v}), item(7, w.a, w.w, 1))
	}
	if e := write(t, c, item(8, "@Param9", pb.WireType_UINT8, 1), uint64(64)); !strings.Contains(e, "most") {
		t.Fatalf("DSCP 64: %q", e)
	}
}

// TestRigOpENerReset resets OpENer both ways. A restart (type 0) closes its connections: the I/O connection is lost
// and comes back by itself. Factory defaults (type 1) also put its QoS settings back: a changed DSCP reads its default
// (47) again.
func TestRigOpENerReset(t *testing.T) {
	io := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "eds": openerEDS(t), "io": "exclusive-owner"})
	in := item(1, "I:0", pb.WireType_UINT16, 1)
	quality := func() uint32 {
		vals, err := io.Read(context.Background(), []*pb.Item{in})
		if err != nil {
			return 0
		}
		return vals[0].GetQuality()
	}
	until := func(what string, d time.Duration, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within %v", what, d)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	until("the I/O connection up", 10*time.Second, func() bool { return quality() == drv.QualityGood })
	c := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "messaging": "unconnected"})
	if e := write(t, c, item(2, "@reset", pb.WireType_STRING, 1), "restart"); e != "" {
		t.Fatalf("restart: %s", e)
	}
	until("the I/O connection lost to the restart", 5*time.Second, func() bool { return quality() != drv.QualityGood })
	until("the I/O connection back", 60*time.Second, func() bool { return quality() == drv.QualityGood })

	if e := write(t, c, item(3, "@0x48/1/5", pb.WireType_UINT8, 1), uint64(40)); e != "" {
		t.Fatal(e)
	}
	waitFor(t, c, `[40]`, item(4, "@0x48/1/5", pb.WireType_UINT8, 1))
	if e := write(t, c, item(5, "@reset", pb.WireType_INT32, 1), int64(1)); e != "" {
		t.Fatalf("factory defaults: %s", e)
	}
	until("the DSCP back at its default", 60*time.Second, func() bool {
		d := rigDial(t, map[string]any{"host": rigOpENer, "controller": "device", "messaging": "unconnected"})
		vals, err := d.Read(context.Background(), []*pb.Item{item(6, "@0x48/1/5", pb.WireType_UINT8, 1)})
		x, _ := drv.FromValue(vals[0])
		return err == nil && x == uint64(47)
	})
	until("the I/O connection back after factory defaults", 60*time.Second, func() bool { return quality() == drv.QualityGood })
}
