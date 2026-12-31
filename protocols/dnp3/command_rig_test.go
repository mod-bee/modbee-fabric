// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// Commands against the rig's outstation of an independent stack (opendnp3): latches 0 and 1, a pulse only at 2, and a
// selection held 3 s.
//
//	docker compose -p modbee-edge-rig -f edge/rig/docker-compose.yml up -d --build dnp3-controls
//	go test -tags rig -run TestRig ./protocols/dnp3/ -v     # DNP3_RIG_HOST=… for another than 172.30.77.86
package dnp3

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestRigSelectOperateCancel(t *testing.T) {
	host := os.Getenv("DNP3_RIG_HOST")
	if host == "" {
		host = "172.30.77.86"
	}
	c := dial(t, `{"host":"`+host+`","port":20000,"outstationAddress":1024,"masterAddress":1,"timeoutMs":2000,"control":"select-operate"}`)
	latch := item(1, "bo:0", pb.WireType_BOOL)
	for _, v := range []*pb.Value{on, off} {
		got, sel := step(t, c, pb.CommandStep_SELECT, latch, v, "", 0)
		if got != "SELECTED" || sel.GetHandle() == "" {
			t.Fatalf("select: %s %v", got, sel)
		}
		if got, _ := step(t, c, pb.CommandStep_OPERATE, latch, v, sel.GetHandle(), 3*time.Second); got != "ACCEPTED FINISHED" {
			t.Errorf("operate: %s", got)
		}
	}
	got, sel := step(t, c, pb.CommandStep_SELECT, latch, on, "", 0)
	if got != "SELECTED" {
		t.Fatalf("select: %s", got)
	}
	if got, _ := step(t, c, pb.CommandStep_CANCEL, latch, on, sel.GetHandle(), 0); got != "CANCELLED" {
		t.Errorf("cancel: %s", got)
	}
	absent := item(1, "bo:40", pb.WireType_BOOL)
	if got, _ := step(t, c, pb.CommandStep_SELECT, absent, on, "", 0); got != "FAILED dnp3/4" {
		t.Errorf("an output the outstation does not have: %s", got)
	}
	if st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: latch, Value: on}}); err != nil || !st[0].GetOk() || st[0].GetPending() {
		t.Errorf("a latch written: %v %v", st, err)
	}
	pulse := opts(item(1, "bo:2", pb.WireType_BOOL), `{"operation":"pulse"}`)
	if st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: pulse, Value: on}}); err != nil || !st[0].GetOk() || !st[0].GetPending() {
		t.Errorf("a pulse, whose end nothing reports: %v %v", st, err)
	}
}
