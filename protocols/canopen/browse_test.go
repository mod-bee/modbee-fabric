// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/otfabric/go-canbus/socketcan/link"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/eds"
	"github.com/otfabric/go-canopen/mpdo"
	"github.com/otfabric/go-canopen/od"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// deviceFile is a device's dictionary as an EDS (or, dcf, a DCF of its current values), the text a connection holds.
func deviceFile(t *testing.T, d *od.Dictionary, dcf bool) string {
	t.Helper()
	f := eds.FromDictionary(d, eds.ExportOptions{DCF: dcf, DeviceInfo: eds.DeviceInfo{ProductName: "Test I/O"}})
	var b bytes.Buffer
	if err := eds.Write(&b, f); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func browse(t *testing.T, c *conn, from string) map[string]*pb.BrowseNode {
	t.Helper()
	out := map[string]*pb.BrowseNode{}
	err := c.Browse(context.Background(), &pb.BrowseRequest{From: from, Depth: 1}, func(n *pb.BrowseNode) error {
		out[n.Address] = n
		return nil
	})
	if err != nil {
		t.Fatalf("browse %q: %v", from, err)
	}
	return out
}

func TestBrowseByEdsAndByScan(t *testing.T) {
	vb := network(t, "canopen-browse")
	setup := func(d *od.Dictionary) { mappable(d, 0x2000, "Setpoint", canopen.Integer16, int64(5)) }
	described := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x191, VendorID: 0x4D2, TPDOs: 1, RPDOs: 1}, setup)
	plain := device(t, vb, od.Config{NodeID: 6, DeviceType: 0x00020192, VendorID: 0x99, DeviceName: "a drive"}, nil)
	for _, n := range []interface{ Start() error }{described, plain} {
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
	}
	c := dialGateway(t, "canopen-browse", `,"edsNodes":"5","eds":`+jsonString(deviceFile(t, described.Dictionary(), false)))

	top := browse(t, c, "")
	for _, a := range []string{"NODE:5", "NODE:6", "SYNC", "TIME", "EMCY", "HEARTBEAT", "NMT", "LSS"} {
		if top[a] == nil {
			t.Fatalf("the top has no %s: %v", a, keys(top))
		}
	}
	if !strings.Contains(top["NODE:5"].Name, "Test I/O") || !strings.Contains(top["NODE:6"].Description, "vendor 0x99") {
		t.Fatalf("nodes %v / %v", top["NODE:5"], top["NODE:6"])
	}
	five := browse(t, c, "NODE:5")
	if n := five["SDO:5:0x2000/0:INTEGER16"]; n == nil || n.Name != "Setpoint" || !n.Writable || n.WireType != pb.WireType_INT16 {
		t.Fatalf("the EDS's object: %v (of %v)", n, keys(five))
	}
	if five["TRANSMIT_PDO_1:5:CONFIG"] == nil || five["GUARD:5"] == nil || five["EMCY:5"] == nil {
		t.Fatalf("node 5: %v", keys(five))
	}
	six := browse(t, c, "NODE:6")
	if n := six["SDO:6:0x1008/0:VISIBLE_STRING"]; n == nil || six["DRIVE:6:STATE"] == nil {
		t.Fatalf("node 6 (no EDS, a CiA 402 drive): %v", keys(six))
	}
	if six["SDO:6:0x1009/0:VISIBLE_STRING"] != nil {
		t.Fatal("an object the node does not answer was listed")
	}
	writeOK(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON), map[string]any{"mapping": []any{"0x2000/0:16"}})
	mapped := browse(t, c, "TRANSMIT_PDO_1:5:CONFIG")
	if n := mapped["TRANSMIT_PDO_1:5:0x2000/0:INTEGER16"]; n == nil || n.Name != "Setpoint" {
		t.Fatalf("TPDO1's objects: %v", keys(mapped))
	}
	lssNodes := browse(t, c, "LSS")
	if lssNodes["LSS:UNCONFIGURED"] == nil || lssNodes["LSS:ASSIGN"] == nil {
		t.Fatalf("LSS: %v", keys(lssNodes))
	}

	saved := canlink.Interfaces
	canlink.Interfaces = func() ([]link.Interface, error) {
		return []link.Interface{{Name: "canopen-browse", Up: true, MTU: 16}, {Name: "down0", MTU: 16}}, nil
	}
	t.Cleanup(func() { canlink.Interfaces = saved })
	var found []*pb.DiscoveredDevice
	if err := (Protocol{}).Discover(context.Background(), &pb.DiscoverRequest{TimeoutMs: 2000}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].DescriptionKey != "Nodes {nodes} (vendor/product)" ||
		!strings.HasPrefix(found[0].DescriptionValues["nodes"], "5 (") || !strings.Contains(found[0].DescriptionValues["nodes"], ", 6 (") ||
		found[0].ConfigJson != `{"interface":"canopen-browse"}` {
		t.Fatalf("discovered %v", found)
	}
}

func keys(m map[string]*pb.BrowseNode) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestBootConfiguresFromTheDcf(t *testing.T) {
	vb := network(t, "canopen-dcf")
	setup := func(d *od.Dictionary) { mappable(d, 0x2000, "Setpoint", canopen.Integer16, int64(5)) }
	template := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x191, HeartbeatMs: 100}, setup)
	if err := template.Dictionary().SetValue(0x2000, 0, int64(321)); err != nil {
		t.Fatal(err)
	}
	dcf := deviceFile(t, template.Dictionary(), true)
	_ = template.Close()
	c := dialGateway(t, "canopen-dcf", `,"boot":"configure","eds":`+jsonString(dcf))
	dev := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x191, HeartbeatMs: 100}, setup)
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "the DCF's value written at boot-up", func() bool { v, _ := dev.Dictionary().GetValue(0x2000, 0); return v == int64(321) })
	eventually(t, c, item(1, "HEARTBEAT:5", pb.WireType_STRING), "OPERATIONAL")
	_ = dev.Dictionary().SetValue(0x2000, 0, int64(0))
	writeOK(t, c, item(1, "NODE:5", pb.WireType_STRING), "CONFIGURE")
	if v, _ := dev.Dictionary().GetValue(0x2000, 0); v != int64(321) {
		t.Fatalf("CONFIGURE left 0x2000 at %v", v)
	}
}

func TestMultiplexedPdos(t *testing.T) {
	vb := network(t, "canopen-mpdo")
	dev := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x191, TPDOs: 1, RPDOs: 1}, func(d *od.Dictionary) {
		mappable(d, 0x2000, "Setpoint", canopen.Integer16, int64(5))
		mappable(d, 0x2001, "Status", canopen.Unsigned8, uint64(0x5A))
		list, err := mpdo.NewScannerList(1, 4, mpdo.ScannerEntry{Index: 0x2001, SubIndex: 0, BlockSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Add(list); err != nil {
			t.Fatal(err)
		}
	})
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	c := dialGateway(t, "canopen-mpdo", "")
	writeOK(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON), map[string]any{"cobId": float64(0x185), "transmissionType": 254.0, "mpdo": "SAM"})
	writeOK(t, c, item(1, "RECEIVE_PDO_1:5:CONFIG", pb.WireType_JSON), map[string]any{"cobId": float64(0x205), "transmissionType": 254.0, "mpdo": "DAM"})
	if cfg := asJSON(t, read(t, c, item(1, "TRANSMIT_PDO_1:5:CONFIG", pb.WireType_JSON))[0]); cfg["mpdo"] != "SAM" {
		t.Fatalf("TPDO1 %v", cfg)
	}
	writeOK(t, c, item(1, "NMT:5", pb.WireType_STRING), "START")
	sam := item(1, "TRANSMIT_PDO_1:5:0x2001/0:UNSIGNED8", pb.WireType_UINT8)
	until(t, "the SAM-MPDO's value", func() bool {
		if p := dev.MPDOProducer(1); p != nil {
			_ = p.Send(context.Background(), 0x2001, 0)
		}
		return read(t, c, sam)[0] == uint64(0x5A)
	})
	writeOK(t, c, item(1, "RECEIVE_PDO_1:5:0x2000/0:INTEGER16", pb.WireType_INT16), int64(-99))
	until(t, "the DAM-MPDO's value in the node", func() bool { v, _ := dev.Dictionary().GetValue(0x2000, 0); return v == int64(-99) })
}
