// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// Commands against the rig's IEC 101 station (lib60870-C).
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d iec101
//	go test -tags rig -run TestRig ./protocols/iec101/ -v     # IEC101_RIG_HOST=… for another than 172.30.77.130
package iec101

import (
	"context"
	"os"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestRigSelectOperateCancel(t *testing.T) {
	host := os.Getenv("IEC101_RIG_HOST")
	if host == "" {
		host = "172.30.77.130"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := (Protocol{}).Dial(ctx, `{"transport":"tcp","host":"`+host+`","port":2401,"linkAddress":3,"timeoutMs":2000}`)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	time.Sleep(time.Second) // the general interrogation answers
	step := func(s pb.CommandStep, options string, v bool, handle string) (string, *pb.CommandEvent) {
		told := ""
		var last *pb.CommandEvent
		o := &pb.CommandOptions{FollowMs: 3000}
		it := &pb.Item{ItemId: 1, Address: "1/100", WireType: pb.WireType_BOOL, OptionsJson: options}
		err := c.(drv.Stepper).Step(drv.WithOptions(ctx, o), &pb.CommandRequest{Step: s, Handle: handle, Options: o,
			Command: &pb.WriteItem{Item: it, Value: drv.ToValue(1, v, 0)}}, func(e *pb.CommandEvent) error {
			told += e.GetStage().String() + " "
			if x := e.GetCause(); x != nil {
				told += x.GetScheme() + "/" + x.GetCode() + " "
			}
			last = e
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return told, last
	}
	const selected, direct = `{"commandAddress":510,"select":"yes"}`, `{"commandAddress":510,"select":"no"}`
	if got, _ := step(pb.CommandStep_OPERATE, direct, true, ""); got[:6] != "FAILED" {
		t.Errorf("an operate with nothing selected: %s", got)
	}
	got, sel := step(pb.CommandStep_SELECT, selected, true, "")
	if got != "SELECTED " || !sel.GetDeviceHeld() {
		t.Fatalf("select: %s%v", got, sel)
	}
	if got, _ := step(pb.CommandStep_CANCEL, selected, true, sel.GetHandle()); got != "CANCELLED " {
		t.Errorf("cancel: %s", got)
	}
	if got, _ := step(pb.CommandStep_OPERATE, direct, true, ""); got[:6] != "FAILED" {
		t.Errorf("an operate after the cancel: %s", got)
	}
	for _, v := range []bool{true, false} {
		_, sel = step(pb.CommandStep_SELECT, selected, v, "")
		if got, _ := step(pb.CommandStep_OPERATE, selected, v, sel.GetHandle()); got != "ACCEPTED FINISHED " {
			t.Errorf("operate %v: %s", v, got)
		}
	}
	if got, _ := step(pb.CommandStep_OPERATE, `{"commandAddress":999,"command":"single"}`, true, ""); got[:6] != "FAILED" {
		t.Errorf("an address the station does not have: %s", got)
	}
}
