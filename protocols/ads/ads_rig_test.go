// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"os"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The same driver against a controller of another make than the library's own: ADS_RIG is a connection's settings, of
// the rig's simulator (edge/rig/sim/ads_sim.py in the platform's repository) or of a real controller with the same
// variables.
func TestAgainstTheRig(t *testing.T) {
	config := os.Getenv("ADS_RIG")
	if config == "" {
		t.Skip("ADS_RIG is not set")
	}
	dialled, err := New().Dial(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dialled.Close() }()
	c := dialled.(*conn)
	id, err := c.Identity(t.Context())
	t.Log(id, err)
	for _, k := range []struct {
		a     string
		w     pb.WireType
		count uint32
		v     any
		want  any
	}{
		{"MAIN.fSpeed", pb.WireType_FLOAT32, 1, 42.5, 42.5},
		{"MAIN.bRun", pb.WireType_BOOL, 1, true, true},
		{"MAIN.iSetpoint", pb.WireType_INT16, 1, int64(-1234), int64(-1234)},
		{"MAIN.uiWord", pb.WireType_UINT16, 1, uint64(65000), uint64(65000)},
		{"MAIN.lrTotal", pb.WireType_FLOAT64, 1, -0.125, -0.125},
		{"MAIN.sName", pb.WireType_STRING, 1, "Line 2", "Line 2"},
		{"MAIN.stMotor.fCurrent", pb.WireType_FLOAT32, 1, 1.5, 1.5},
		{"MAIN.nValues[3]", pb.WireType_INT16, 1, int64(-7), int64(-7)},
		{"MAIN.nValues", pb.WireType_INT16, 10, []any{1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0}, "[1,2,3,4,5,6,7,8,9,10]"},
		{"MAIN.nValues[8]", pb.WireType_INT16, 2, []any{0.0, 1.0}, "[0,1]"},
		{"MAIN.stMotor", pb.WireType_JSON, 1, map[string]any{"bOn": true, "fCurrent": 2.25}, `{"bOn":true,"fCurrent":2.25}`},
		{"0x4040/12", pb.WireType_UINT16, 1, uint64(4242), uint64(4242)},
	} {
		it := item(k.a, k.w, k.count)
		if e := write(t, c, it, k.v); e != "" {
			t.Errorf("%s: %s", k.a, e)
		} else if got := readOne(t, c, it); got != k.want {
			t.Errorf("%s: %v, want %v", k.a, got, k.want)
		}
	}
	for _, a := range []string{"@state", "@program"} {
		t.Log(a, readOne(t, c, item(a, pb.WireType_STRING, 1)))
	}
	n := 0
	if err := c.Browse(t.Context(), &pb.BrowseRequest{From: "MAIN"}, func(*pb.BrowseNode) error { n++; return nil }); err != nil || n < 9 {
		t.Errorf("browse: %d variables, %v", n, err)
	}
}
