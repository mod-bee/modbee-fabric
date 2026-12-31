// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsserver

import (
	"encoding/json"
	"net"
	"testing"

	"github.com/mod-bee/modbee-fabric/protocols/ads"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// One gateway reads and writes another: the driver of protocols/ads at this server.
func TestTheDriverReadsThisServer(t *testing.T) {
	s, _, at := start(t, config(1, points...))
	s.SetValues(values())
	host, port, _ := net.SplitHostPort(at)
	cfg, _ := json.Marshal(map[string]any{"host": host, "port": json.Number(port), "targetAmsNetId": deviceID, "sourceAmsNetId": aliceID, "timeoutMs": 2000})
	c, err := ads.New().Dial(t.Context(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	items := []*pb.Item{
		{ItemId: 1, Address: "MAIN.fSpeed", WireType: pb.WireType_FLOAT32, Count: 1, BitIndex: -1},
		{ItemId: 2, Address: "GVL.aLevels", WireType: pb.WireType_INT16, Count: 4, BitIndex: -1},
		{ItemId: 3, Address: "MAIN.nStarts", WireType: pb.WireType_INT32, Count: 1, BitIndex: -1},
	}
	read := func() []*pb.Value {
		t.Helper()
		v, err := c.Read(t.Context(), items)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := read(); v[0].GetD() != 12.5 || v[1].GetJson() != "[1,2,3,4]" || v[2].GetI() != 42 {
		t.Errorf("read %v", v)
	}
	st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: items[0], Value: drv.ToValue(1, 20.5, 0)}})
	if err != nil || !st[0].GetOk() {
		t.Errorf("written: %v, %v", st, err)
	}
	s.SetValues([]northbound.Value{{ID: "starts", V: 42.0, Q: 0}})
	if v := read(); v[0].GetD() != 20.5 || v[2].GetQuality() == drv.QualityGood {
		t.Errorf("one is written and one is not good: %v", v)
	}
	s.SetValues([]northbound.Value{{ID: "starts", V: 43.0, Q: 192}})
	if v := read(); v[2].GetQuality() != drv.QualityGood || v[2].GetI() != 43 {
		t.Errorf("good again: %v", v[2])
	}
	if err := s.SetConfig(config(2, append([]Point{{TagID: "speed", Name: "MAIN.nStarts", Type: "REAL"}}, points[0], points[5])...)); err != nil {
		t.Fatal(err)
	}
	if v := read(); v[1].GetJson() != "[1,2,3,4]" {
		t.Errorf("after a new map: %v", v)
	}
}
