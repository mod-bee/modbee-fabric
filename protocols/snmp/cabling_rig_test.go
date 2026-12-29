// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Real agents are asked: MODBEE_SNMP_RIG names their addresses, apart by commas; MODBEE_SNMP_RIG_FOR how long the first
// one's cabling and traffic are followed.
func TestRigCabling(t *testing.T) {
	hosts := strings.Split(os.Getenv("MODBEE_SNMP_RIG"), ",")
	if hosts[0] == "" {
		t.Skip("no rig")
	}
	config := func(h string) string {
		js, _ := json.Marshal(map[string]any{"host": h, "version": "v2c", "community": "public"})
		return string(js)
	}
	for _, h := range hosts {
		c, err := (Protocol{}).Dial(t.Context(), config(h))
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now()
		vals, err := c.Read(t.Context(), []*pb.Item{item(1, pointCabling, pb.WireType_STRING)})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s in %v: %s", h, time.Since(at).Round(time.Millisecond), vals[0].GetS())
		_ = c.Close()
	}
	js, _ := json.Marshal(map[string]any{"range": strings.Join(append(hosts, "10.77.0.10", "10.77.0.99"), ","), "version": "v2c", "community": "public"})
	at := time.Now()
	err := (Protocol{}).Discover(t.Context(), &pb.DiscoverRequest{ConfigJson: string(js)}, func(d *pb.DiscoveredDevice) error {
		t.Logf("found after %v: %s %s %v", time.Since(at).Round(time.Millisecond), d.GetName(), d.GetConfigJson(), d.GetDescriptionValues())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	long, _ := time.ParseDuration(os.Getenv("MODBEE_SNMP_RIG_FOR"))
	if long == 0 {
		return
	}
	c, err := (Protocol{}).Dial(t.Context(), config(hosts[0]))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), long)
	defer cancel()
	start := time.Now()
	stop, err := c.(*conn).Subscribe(ctx, []*pb.Item{item(1, pointCabling, pb.WireType_STRING), item(2, pointTraffic, pb.WireType_STRING), item(3, "port/3/in", pb.WireType_FLOAT64), item(4, "port/3/up", pb.WireType_BOOL)}, 5000, func(vs []*pb.Value) {
		for _, v := range vs {
			t.Logf("%6v item %d: %.700v", time.Since(start).Round(100*time.Millisecond), v.GetItemId(), v.GetV())
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	stop()
}
