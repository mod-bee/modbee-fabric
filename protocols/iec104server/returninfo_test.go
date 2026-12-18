// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"context"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// A write with no read-back (the PLC's: it reaches the program at its next run) has the point's next change reported
// as the command's return information (cause 11); a change after that is spontaneous again (cause 3).
func TestACommandsChangeIsItsReturnInformation(t *testing.T) {
	s, addr := start(t, &fakeCore{noReadBack: true}, Config{})
	s.SetValues([]northbound.Value{val("run", true, 192)})
	c, col := dial(t, addr)
	if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 6001, Value: false}); err != nil {
		t.Fatal(err)
	}
	col.wait(t, func(a *asdu.ASDU) bool { return a.Type == asdu.C_SC_NA_1 && a.Cause == asdu.CauseActivationTerm })
	s.SetValues([]northbound.Value{val("run", false, 192)}) // the program ran with it
	back := col.wait(t, func(a *asdu.ASDU) bool { return a.Type == asdu.M_SP_NA_1 && a.Cause != asdu.CauseInterrogatedStation })
	if back.Cause != asdu.CauseReturnRemote || back.First().(asdu.SinglePoint).Value {
		t.Fatalf("the command's change: %v", back)
	}
	s.SetValues([]northbound.Value{val("run", true, 192)}) // the program's own change
	again := col.wait(t, func(a *asdu.ASDU) bool { return a.Type == asdu.M_SP_NA_1 && a.First().(asdu.SinglePoint).Value })
	if again.Cause != asdu.CauseSpontaneous {
		t.Fatalf("a later change: %v", again)
	}
}
