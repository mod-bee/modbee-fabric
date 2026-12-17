// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// The KNX driver against the rig's installation (edge/rig/knx): knxd's KNXnet/IP server and knx_device.py on its bus.
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d --build knx
//	go test -tags rig ./internal/knx/ -v                 # KNX_RIG_HOST=… for another server than 172.30.77.25
package knx

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func rigDial(t *testing.T) *conn {
	t.Helper()
	host := os.Getenv("KNX_RIG_HOST")
	if host == "" {
		host = "172.30.77.25"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"host":"`+host+`","timeoutMs":2000}`)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func TestRigReadsTheGroupObjects(t *testing.T) {
	c := rigDial(t)
	// The gateway as it describes itself (its name, KNX address and medium), not the stand-in for no description.
	if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "(KNX ") {
		t.Fatalf("identity %q, %v", id, err)
	}
	items := []*pb.Item{
		item("1/1/1:DPT_Switch", pb.WireType_BOOL),
		item("1/1/2:DPT_Value_Temp", pb.WireType_FLOAT32),
		item("1/1/3:DPT_Value_1_Ucount", pb.WireType_UINT8),
		item("1/1/4:DPT_Value_2_Count", pb.WireType_INT16),
		item("1/1/6:DPT_Value_Power", pb.WireType_FLOAT32),
		item("1/1/7:DPT_String_8859_1", pb.WireType_STRING),
		item("3/50:DPT_Value_2_Ucount", pb.WireType_UINT16),
		item("1/7/7:DPT_Switch", pb.WireType_BOOL), // no device answers it
	}
	want := []any{true, 21.5, uint64(165), int64(-1234), 1234.5, "Line 1", uint64(8000)}
	vals, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	for i, w := range want {
		got, _ := drv.FromValue(vals[i])
		if vals[i].GetQuality() != drv.QualityGood || got != w {
			t.Fatalf("%s: %v (quality %d), want %v", items[i].Address, got, vals[i].GetQuality(), w)
		}
	}
	if q := vals[len(vals)-1].GetQuality(); q != drv.QualityBad {
		t.Fatalf("an unanswered group address read %d, not bad", q)
	}
}

func TestRigWritesAreReadBackAndReported(t *testing.T) {
	c := rigDial(t)
	it := item("1/2/3:DPT_Value_2_Count", pb.WireType_INT16)
	temp := item("1/2/2:DPT_Value_Temp", pb.WireType_FLOAT32)
	temp.ItemId = 2
	var mu sync.Mutex
	seen := map[string]any{}
	stop, err := c.Subscribe(context.Background(), []*pb.Item{it, temp}, 200, func(vs []*pb.Value) {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			x, _ := drv.FromValue(v)
			if v.GetItemId() == 1 {
				seen["x"] = x
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, x := range []int64{-300, 7} {
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(1, x, 0)}})
		if err != nil || !st[0].GetOk() {
			t.Fatalf("write %d: %v %v", x, st, err)
		}
		vals, err := c.Read(context.Background(), []*pb.Item{it})
		if got, _ := drv.FromValue(vals[0]); err != nil || got != x {
			t.Fatalf("read back %v, want %d (%v)", got, x, err)
		}
		mu.Lock()
		reported := seen["x"]
		mu.Unlock()
		if reported != x {
			t.Fatalf("the subscription reported %v, want %d", reported, x)
		}
	}
	for _, x := range []float64{21.5, -2.25} {
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: temp, Value: drv.ToValue(2, x, 0)}})
		if err != nil || !st[0].GetOk() {
			t.Fatalf("write %v: %v %v", x, st, err)
		}
		vals, _ := c.Read(context.Background(), []*pb.Item{temp})
		if got, _ := drv.FromValue(vals[0]); got != x {
			t.Fatalf("1/2/2 read back %v, want %v", got, x)
		}
	}
}

func TestRigDatesTimesAndStructures(t *testing.T) {
	c := rigDial(t)
	at := func(id uint32, a string, w pb.WireType) *pb.Item {
		return &pb.Item{ItemId: id, Address: a, WireType: w, BitIndex: -1}
	}
	items := []*pb.Item{
		at(1, "1/3/1:DPT_Date", pb.WireType_STRING),
		at(2, "1/3/2:DPT_TimeOfDay", pb.WireType_STRING),
		at(3, "1/3/3:DPT_DateTime", pb.WireType_STRING),
		at(4, "1/3/4:DPT_Colour_RGB", pb.WireType_JSON),
		at(5, "1/3/5:DPT_Scaling", pb.WireType_FLOAT32),
		at(6, "1/3/6:DPT_Angle", pb.WireType_FLOAT32),
		at(7, "1/3/3:DPT_DateTime", pb.WireType_DATETIME),
	}
	vals, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`"2026-10-28"`, `"Wed 22:35:10"`, `"2026-10-28T22:35:10"`, `{"b":1,"g":128,"r":255}`, `100`, `90.35294`}
	for i, w := range want {
		got, _ := drv.FromValue(vals[i])
		if f, ok := got.(float64); ok {
			got = float32(f)
		}
		b, _ := json.Marshal(got)
		if vals[i].GetQuality() != drv.QualityGood || string(b) != w {
			t.Fatalf("%s: %s (quality %d), want %s", items[i].Address, b, vals[i].GetQuality(), w)
		}
	}
	if got, _ := drv.FromValue(vals[6]); got != time.Date(2026, 10, 28, 22, 35, 10, 0, time.Local).Format(time.RFC3339) {
		t.Fatalf("date and time as a datetime: %v", got)
	}
	for _, w := range []struct {
		it *pb.Item
		v  any
	}{
		{at(11, "1/4/1:DPT_Date", pb.WireType_STRING), "1999-12-31"},
		{at(12, "1/4/2:DPT_TimeOfDay", pb.WireType_STRING), "Sun 07:00:05"},
		{at(13, "1/4/3:DPT_DateTime", pb.WireType_STRING), "2001-02-03T04:05:06"},
		{at(14, "1/4/4:DPT_Colour_RGB", pb.WireType_JSON), map[string]any{"r": 1.0, "g": 2.0, "b": 3.0}},
		{at(15, "1/4/5:DPT_Scaling", pb.WireType_FLOAT32), 20.0},
		{at(16, "1/4/6:DPT_Angle", pb.WireType_FLOAT32), 72.0},
	} {
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: w.it, Value: drv.ToValue(w.it.ItemId, w.v, 0)}})
		if err != nil || !st[0].GetOk() {
			t.Fatalf("write %s ← %v: %v %v", w.it.Address, w.v, st, err)
		}
		// Asked on the bus, not the gateway's own memory of its write: the device holds it.
		forget(t, c, w.it)
		vals, err := c.Read(context.Background(), []*pb.Item{w.it})
		got, _ := drv.FromValue(vals[0])
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(w.v)
		if err != nil || string(a) != string(b) {
			t.Fatalf("%s read back %s, wrote %s (%v)", w.it.Address, a, b, err)
		}
	}
}

// forget drops what the connection knows of a point's group address, so the next read asks the bus.
func forget(t *testing.T, c *conn, it *pb.Item) {
	t.Helper()
	p, err := pointOf(it)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	delete(c.state, p.ga)
	c.mu.Unlock()
}

// Composite types read and write their fields: 232.601 HSV's scaled (degrees, %), 251.600 RGBW's levels as sent.
func TestRigScaledStructureFields(t *testing.T) {
	c := rigDial(t)
	for _, x := range []struct {
		read, write string
		value       map[string]any
	}{
		{"1/3/7:DPT_Colour_HSV", "1/4/7:DPT_Colour_HSV", map[string]any{"h": 72.0, "s": 20.0, "v": 100.0}},
		{"1/3/8:DPT_Colour_RGBW", "1/4/8:DPT_Colour_RGBW", map[string]any{"r": 255.0, "g": 51.0, "b": 0.0, "w": 102.0,
			"validR": true, "validG": false, "validB": true, "validW": true}},
	} {
		want, _ := json.Marshal(x.value)
		r := &pb.Item{ItemId: 1, Address: x.read, WireType: pb.WireType_JSON, BitIndex: -1}
		vals, err := c.Read(context.Background(), []*pb.Item{r})
		got, _ := drv.FromValue(vals[0])
		a, _ := json.Marshal(got)
		if err != nil || string(a) != string(want) {
			t.Fatalf("%s read %s, want %s (%v)", x.read, a, want, err)
		}
		w := &pb.Item{ItemId: 2, Address: x.write, WireType: pb.WireType_JSON, BitIndex: -1}
		st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: w, Value: drv.ToValue(2, x.value, 0)}})
		if err != nil || !st[0].GetOk() {
			t.Fatalf("write %s: %v %v", x.write, st, err)
		}
		forget(t, c, w)
		vals, err = c.Read(context.Background(), []*pb.Item{w})
		got, _ = drv.FromValue(vals[0])
		a, _ = json.Marshal(got)
		if err != nil || string(a) != string(want) {
			t.Fatalf("%s read back %s from the device, wrote %s (%v)", x.write, a, want, err)
		}
	}
}

// rigNet is the host's address on the rig's network, where routing and the search go out (KNX_RIG_NET for another).
func rigNet() string {
	if n := os.Getenv("KNX_RIG_NET"); n != "" {
		return n
	}
	return "172.30.77.1"
}

// Routing: the gateway joins the multicast group on the rig's network and knxd routes between it and its bus.
func TestRigRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dc, err := (Protocol{}).Dial(ctx, `{"transport":"routing","localInterface":"`+rigNet()+`","sourceAddress":"1.1.250","timeoutMs":2000}`)
	if err != nil {
		t.Fatalf("routing: %v", err)
	}
	c := dc.(*conn)
	t.Cleanup(func() { _ = c.Close() })
	if id, _ := c.Identity(ctx); !strings.Contains(id, "routing, group 224.0.23.12:3671") {
		t.Fatalf("identity %q", id)
	}
	if v := readOne(t, c, "1/1/2:DPT_Value_Temp", pb.WireType_FLOAT64); v != 21.5 {
		t.Fatalf("1/1/2 reads %v", v)
	}
	flags := map[string]any{"roomHMax": false, "roomHConf": true, "dhwLegio": false, "dhwNorm": false, "overrun": false,
		"oversupply": false, "protection": true, "forceRequest": false}
	if e := writeOne(t, c, "1/4/9:DPT_ForceSign", pb.WireType_JSON, flags); e != "" {
		t.Fatal(e)
	}
	c.mu.Lock()
	delete(c.state, ga(t, "1/4/9")) // read it from the device, not from the gateway's own write
	c.mu.Unlock()
	if v := readOne(t, c, "1/4/9:DPT_ForceSign", pb.WireType_UINT8); v != uint64(0b0100_0010) {
		t.Fatalf("1/4/9 reads %v back", v)
	}
}

// A KNXnet/IP search on the rig's network finds knxd.
func TestRigDiscover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var found []*pb.DiscoveredDevice
	err := (Protocol{}).Discover(ctx, &pb.DiscoverRequest{ConfigJson: `{"localInterface":"` + rigNet() + `"}`}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	})
	if err != nil || len(found) == 0 || !strings.Contains(found[0].GetConfigJson(), `"host":"172.30.77.25"`) {
		t.Fatalf("found %v, %v", found, err)
	}
}
