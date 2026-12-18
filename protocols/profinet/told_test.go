// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	"github.com/otfabric/go-profinet/pnio"
)

// A diagnosis point is read again when the device's alarm announces the change, not at the scan's period (a minute
// here), and not by a record read every period.
func TestADiagnosisIsReadAtItsAlarm(t *testing.T) {
	r := newRig(t)
	c := r.dial(t)
	got := make(chan []*pb.Value, 8)
	stop, err := c.Subscribe(context.Background(), []*pb.Item{item(1, "4.1/diagnosis", pb.WireType_JSON), item(2, "state", pb.WireType_STRING)}, 60_000,
		func(v []*pb.Value) { got <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	first := <-got
	if len(first) != 2 || first[0].GetJson() != "[]" || first[1].GetS() != "running" {
		t.Fatalf("the current values: %v", first)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.dev.AddDiagnosis(ctx, 4, 1, pnio.DiagnosisItem{ChannelNumber: 1, ErrorType: pnio.ChannelErrLineBreak}); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if len(v) != 1 || v[0].GetItemId() != 1 || !strings.Contains(v[0].GetJson(), `"error":"line break"`) {
			t.Fatalf("reported %v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the diagnosis was not reported at its alarm")
	}
}
