// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"strings"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-sunspec"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func f64(v float64) *float64 { return &v }

// The gateway as a SunSpec device on its own unit id, read by go-sunspec's client: the common model from the
// identity, an inverter's points from tags with their scale factors fixed, a repeating group; a point whose tag is not
// Good is not implemented; a client's write of a writable control point goes through core; the register map's unit
// stays the register map's.
func TestSunSpecDevice(t *testing.T) {
	core := &fakeCore{}
	ss := &SunSpec{UnitID: 3, BaseAddress: 40000, Common: SunSpecCommon{Manufacturer: "ModBee", Model: "Edge Gateway", Version: "1.2", SerialNumber: "GW-7"},
		Models: []SunSpecModel{
			{ID: 103, Points: []SunSpecPoint{
				{Point: "W", TagID: "temp", Path: "Line 1/temp"}, {Point: "W_SF", Value: f64(-1)},
				{Point: "A", TagID: "lost", Path: "Line 2/level"}, {Point: "A_SF", Value: f64(0)},
				{Point: "St", TagID: "speed", Path: "Line 1/speed"},
			}},
			{ID: 123, Points: []SunSpecPoint{{Point: "WMaxLimPct", TagID: "big", Writable: true, Path: "Line 1/big"}, {Point: "WMaxLimPct_SF", Value: f64(0)}}},
			{ID: 160, Points: []SunSpecPoint{{Point: "DCA_SF", Value: f64(0)}, {Point: "module[2].DCA", TagID: "ro", Path: "Line 1/limit"}}},
		}}
	s, addr := start(t, core, Config{Version: 1, UnitIDs: []int{1}, Points: testMap, SunSpec: ss})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := gomodbus.New(gomodbus.NewConfig(gomodbus.TransportConfig{URL: "tcp://" + addr}, gomodbus.ExecutionConfig{}, gomodbus.ObservabilityConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.OpenContext(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dev, err := sunspec.Discover(ctx, c, &sunspec.DiscoverOptions{UnitID: 3, BaseAddresses: []uint16{40000}})
	if err != nil {
		t.Fatal(err)
	}
	common, err := dev.ReadModelByID(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if mn, sn := common.Point("Mn"), common.Point("SN"); mn == nil || mn.RawValue != "ModBee" || sn.RawValue != "GW-7" {
		t.Fatalf("common %+v %+v", mn, sn)
	}
	inv, err := dev.ReadModelByID(ctx, 103)
	if err != nil {
		t.Fatal(err)
	}
	if w := inv.Point("W"); w == nil || w.ScaledValue == nil || *w.ScaledValue != 21.5 {
		t.Fatalf("W %+v", w)
	}
	if a := inv.Point("A"); a == nil || a.Implemented {
		t.Fatalf("a value that is not Good is served: %+v", a)
	}
	mppt, err := dev.ReadModelByID(ctx, 160)
	if err != nil {
		t.Fatal(err)
	}
	if p := mppt.PointAt("module[2].DCA"); p == nil || p.ScaledValue == nil || *p.ScaledValue != 9 {
		t.Fatalf("module[2].DCA %+v", p)
	}
	// A live change reaches the point.
	s.TakeValues([]northbound.Value{{ID: "temp", V: 30.25, Q: 192}})
	if inv, _ = dev.ReadModelByID(ctx, 103); *inv.Point("W").ScaledValue != 30.3 && *inv.Point("W").ScaledValue != 30.2 {
		t.Fatalf("W after the change %v", *inv.Point("W").ScaledValue)
	}
	// Core's live values push the written value while the write is decided, as the real core does.
	core.pushed = func(id string, v any) { s.TakeValues([]northbound.Value{{ID: id, V: v, Q: 192}}) }
	if _, err := dev.WritePoint(ctx, dev.ModelsByID(123)[0], "WMaxLimPct", 80.0); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || !strings.HasPrefix(w[0], "big=80 by 127.0.0.1") {
		t.Fatalf("writes %v", w)
	}
	// The register map's unit is its own.
	if regs, err := c.ReadRegisters(ctx, 1, 0, 1, gomodbus.HoldingRegister); err != nil || len(regs) != 1 {
		t.Fatalf("register map %v %v", regs, err)
	}
	// A config with the SunSpec device on the register map's unit, or an unknown point, is refused.
	bad := *ss
	bad.UnitID = 1
	if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, SunSpec: &bad}); err == nil {
		t.Fatal("two devices on one unit")
	}
	bad = *ss
	bad.Models = []SunSpecModel{{ID: 103, Points: []SunSpecPoint{{Point: "Watts", TagID: "temp"}}}}
	if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, SunSpec: &bad}); err == nil {
		t.Fatal("a point model 103 does not have")
	}
}
