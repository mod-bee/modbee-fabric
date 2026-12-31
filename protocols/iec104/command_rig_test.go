// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// Commands against the rig's stations: the switchgear of iec104 (edge/rig/sim/iec104_sim.py, c104), which leaves a
// deactivation unanswered, and iec104-lib60870 (lib60870-C), which answers one.
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d --build iec104 iec104-lib60870
//	go test -tags rig -run TestRig ./protocols/iec104/ -v     # IEC104_RIG_HOST=…, IEC104_RIG_LIB60870=… for others
package iec104

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func rigStation(t *testing.T, env, host string) drv.Conn {
	t.Helper()
	if h := os.Getenv(env); h != "" {
		host = h
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"host":"`+host+`","port":2404,"timeoutMs":4000}`)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	time.Sleep(time.Second) // the general interrogation answers
	return c
}

func rigWrite(t *testing.T, c drv.Conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := c.Write(ctx, []*pb.WriteItem{{Item: it, Value: drv.ToValue(1, v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func rigPosition(t *testing.T, c drv.Conn, it *pb.Item) any {
	t.Helper()
	vals, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := drv.FromValue(vals[0])
	return v
}

// The motor disconnector (12 s of travel, select before operate only), one way and back.
func TestRigDisconnector(t *testing.T) {
	c := rigStation(t, "IEC104_RIG_HOST", "172.30.77.17")
	it := item(1, "47/70", pb.WireType_UINT8, `{"commandAddress":71,"select":"yes"}`)
	direct := item(1, "47/70", pb.WireType_UINT8, `{"commandAddress":71,"select":"no"}`)
	if got, _ := step(t, c, pb.CommandStep_OPERATE, direct, uint64(2), "", 0); got[:6] != "FAILED" {
		t.Errorf("an operate with nothing selected: %s", got)
	}
	got, sel := step(t, c, pb.CommandStep_SELECT, it, uint64(2), "", 0)
	if got != "SELECTED" || !sel.GetDeviceHeld() {
		t.Fatalf("select: %s %v", got, sel)
	}
	started := time.Now()
	got, _ = step(t, c, pb.CommandStep_OPERATE, it, uint64(2), sel.GetHandle(), 20*time.Second)
	t.Logf("operate: %s after %s, position %v", got, time.Since(started).Round(100*time.Millisecond), rigPosition(t, c, it))
	if got != "ACCEPTED FINISHED" {
		t.Errorf("operate: %s", got)
	}
	time.Sleep(time.Until(started.Add(13 * time.Second)))
	if p := rigPosition(t, c, it); p != uint64(2) {
		t.Errorf("the disconnector is at %v", p)
	}
	st := rigWrite(t, c, it, uint64(1))
	if !st.GetOk() || !st.GetPending() {
		t.Errorf("a write shorter than the travel: %v", st)
	}
	time.Sleep(time.Second)
	if p := rigPosition(t, c, it); p != uint64(0) {
		t.Errorf("on its way back the disconnector is at %v", p)
	}
	time.Sleep(12 * time.Second)
	if p := rigPosition(t, c, it); p != uint64(1) {
		t.Errorf("the disconnector is back at %v", p)
	}
}

func TestRigSwitchRefusalAndSilence(t *testing.T) {
	c := rigStation(t, "IEC104_RIG_HOST", "172.30.77.17")
	sw := item(1, "47/72", pb.WireType_BOOL, `{"commandAddress":73}`)
	if st := rigWrite(t, c, sw, true); !st.GetOk() || st.GetPending() {
		t.Errorf("a switch that arrives while the write waits: %v", st)
	}
	if p := rigPosition(t, c, sw); p != true {
		t.Errorf("the switch is at %v", p)
	}
	if st := rigWrite(t, c, sw, false); !st.GetOk() || st.GetPending() {
		t.Errorf("back: %v", st)
	}
	refusing := item(1, "47/12", pb.WireType_BOOL, `{"commandAddress":75}`)
	if st := rigWrite(t, c, refusing, true); st.GetOk() || st.GetCause().GetScheme() != "iec60870" {
		t.Errorf("a refusal: %v", st)
	}
	still := item(1, "47/76", pb.WireType_BOOL, `{"commandAddress":77}`)
	if st := rigWrite(t, c, still, true); !st.GetOk() || !st.GetPending() {
		t.Errorf("accepted, and never moving: %v", st)
	}
}

// A selection let go: the station confirms the deactivation and executes nothing until it is selected again.
func TestRigCancel(t *testing.T) {
	c := rigStation(t, "IEC104_RIG_LIB60870", "172.30.77.27")
	it := item(1, "1/100", pb.WireType_BOOL, `{"commandAddress":510,"select":"yes"}`)
	direct := item(1, "1/100", pb.WireType_BOOL, `{"commandAddress":510,"select":"no"}`)
	got, sel := step(t, c, pb.CommandStep_SELECT, it, true, "", 0)
	if got != "SELECTED" {
		t.Fatalf("select: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_CANCEL, it, true, sel.GetHandle(), 0); got != "CANCELLED" {
		t.Errorf("cancel: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_OPERATE, direct, true, "", 0); got[:6] != "FAILED" {
		t.Errorf("an operate after the cancel: %s", got)
	}
	for _, v := range []bool{true, false} {
		_, sel = step(t, c, pb.CommandStep_SELECT, it, v, "", 0)
		if got, _ := step(t, c, pb.CommandStep_OPERATE, it, v, sel.GetHandle(), 3*time.Second); got != "ACCEPTED FINISHED" {
			t.Errorf("operate %v: %s", v, got)
		}
	}
}

// A cancelled select at both stations: one confirms it as the standard says (9), the other as an activation (7).
func TestRigCancelAtBothStations(t *testing.T) {
	for _, x := range []struct {
		name, env, host, address string
		command                  int
		v                        any
		w                        pb.WireType
	}{
		{"with 7", "IEC104_RIG_HOST", "172.30.77.17", "47/70", 71, uint64(2), pb.WireType_UINT8},
		{"with 9", "IEC104_RIG_LIB60870", "172.30.77.27", "1/100", 510, true, pb.WireType_BOOL},
	} {
		t.Run(x.name, func(t *testing.T) {
			c := rigStation(t, x.env, x.host)
			it := item(1, x.address, x.w, fmt.Sprintf(`{"commandAddress":%d,"select":"yes","command":"%s"}`, x.command, map[bool]string{true: "single", false: "double"}[x.w == pb.WireType_BOOL]))
			for range 2 { // the second select finds the point free
				got, sel := step(t, c, pb.CommandStep_SELECT, it, x.v, "", 0)
				if got != "SELECTED" {
					t.Fatalf("select: %s", got)
				}
				if got, _ := step(t, c, pb.CommandStep_CANCEL, it, x.v, sel.GetHandle(), 0); got != "CANCELLED" {
					t.Fatalf("cancel: %s", got)
				}
			}
			time.Sleep(9 * time.Second) // past the time after which the line was ended
			select {
			case err := <-c.(interface{ Failed() <-chan error }).Failed():
				t.Fatalf("the line ended: %v", err)
			default:
			}
		})
	}
}
