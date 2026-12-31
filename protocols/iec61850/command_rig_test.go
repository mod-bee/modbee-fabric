// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// Commands against the rig's IEDs of two independent stacks (libiec61850 and iec61850bean), which serve one fixture:
// SPCSO1 direct, SPCSO2 select before operate, SPCSO3 the same with enhanced security. The second's server has neither
// a select with value nor a cancel, so its selections only end operated.
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d iec61850-ied iec61850-bean
//	go test -tags rig -run TestRig ./protocols/iec61850/ -v     # IEC61850_RIG_HOSTS=a,b for others
package iec61850

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestRigSelectOperateCancel(t *testing.T) {
	hosts := os.Getenv("IEC61850_RIG_HOSTS")
	if hosts == "" {
		hosts = "172.30.77.135,172.30.77.136"
	}
	for i, host := range strings.Split(hosts, ",") {
		full := i == 0
		t.Run(host, func(t *testing.T) {
			connect := func() drv.Conn {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				c, err := (Protocol{}).Dial(ctx, `{"host":"`+host+`","port":102,"timeoutMs":2000}`)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				t.Cleanup(func() { _ = c.Close() })
				return c
			}
			c := connect()
			run := func(c drv.Conn, s pb.CommandStep, point string, v bool, handle string) (string, *pb.CommandEvent) {
				o := &pb.CommandOptions{Origin: pb.CommandOrigin_REMOTE_PERSON, Ident: "rig", FollowMs: 3000}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				var out []*pb.CommandEvent
				err := c.(drv.Stepper).Step(drv.WithOptions(ctx, o), &pb.CommandRequest{Step: s, Handle: handle, Options: o,
					Command: &pb.WriteItem{Item: item(1, "InteropIEDInteropLD/GGIO1."+point+"[CO]", pb.WireType_BOOL, ""), Value: drv.ToValue(1, v, 0)}},
					func(e *pb.CommandEvent) error { out = append(out, e); return nil })
				if err != nil {
					t.Fatalf("%s %s: %v", s, point, err)
				}
				t.Logf("%s %s %v: %s", s, point, v, stages(out))
				return stages(out), out[len(out)-1]
			}
			position := func(point string) any {
				vals, err := c.Read(context.Background(), []*pb.Item{item(1, "InteropIEDInteropLD/GGIO1."+point+".stVal[ST]", pb.WireType_BOOL, "")})
				if err != nil {
					t.Fatal(err)
				}
				v, _ := drv.FromValue(vals[0])
				return v
			}
			if got, _ := run(c, pb.CommandStep_OPERATE, "SPCSO1", true, ""); !strings.HasPrefix(got, "ACCEPTED") || position("SPCSO1") != true {
				t.Errorf("direct: %s, now %v", got, position("SPCSO1"))
			}
			for _, point := range []string{"SPCSO2", "SPCSO3"} {
				if !full && point == "SPCSO3" {
					continue
				}
				for _, v := range []bool{true, false} {
					got, sel := run(c, pb.CommandStep_SELECT, point, v, "")
					if got != "SELECTED " || !sel.GetDeviceHeld() {
						t.Fatalf("select: %s", got)
					}
					rival := connect()
					if got, _ := run(rival, pb.CommandStep_SELECT, point, v, ""); !strings.HasPrefix(got, "FAILED") {
						t.Errorf("another client's select of what is selected: %s", got)
					}
					_ = rival.Close()
					end := "ACCEPTED "
					if point == "SPCSO3" {
						end = "ACCEPTED FINISHED "
					}
					if got, _ := run(c, pb.CommandStep_OPERATE, point, v, sel.GetHandle()); got != end || position(point) != v {
						t.Errorf("operate %v: %s, now %v", v, got, position(point))
					}
				}
				if !full {
					continue
				}
				_, sel := run(c, pb.CommandStep_SELECT, point, true, "")
				if got, _ := run(c, pb.CommandStep_CANCEL, point, true, sel.GetHandle()); got != "CANCELLED " {
					t.Errorf("cancel: %s", got)
				}
				other := connect()
				if got, sel := run(other, pb.CommandStep_SELECT, point, true, ""); got != "SELECTED " {
					t.Errorf("another client's select after the cancel: %s", got)
				} else {
					run(other, pb.CommandStep_CANCEL, point, true, sel.GetHandle())
				}
				_ = other.Close()
				if position(point) != false {
					t.Errorf("a cancelled command moved %s", point)
				}
			}
		})
	}
}
