// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/server"
)

// integrities counts the integrity polls (READs of class 0) an outstation receives.
type integrities struct {
	dnp3.NopMetrics
	n atomic.Int32
}

func (m *integrities) OnFragmentReceived(_ net.Addr, f *app.Fragment, _ int) {
	if f.Function == app.FuncRead && slices.ContainsFunc(f.Headers, func(h app.Header) bool { return h.GV == app.G60V1 }) {
		m.n.Add(1)
	}
}

// IEEE 1815-2012 5.1.1.2 Rule 1: one integrity poll at master startup, with unsolicited reporting or without; what it
// carried is in hand when Dial returns.
func TestOneIntegrityPollAtStartup(t *testing.T) {
	for _, unsolicited := range []bool{true, false} {
		polls := &integrities{}
		_, port := plantAt(t, server.WithMetrics(polls))
		c := dial(t, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000,"unsolicited":%t}`, port, unsolicited))
		if got := c.reportedTypes(); !slices.Contains(got, "analog-input") || !slices.Contains(got, "counter") {
			t.Fatalf("unsolicited %t: at Dial's return the outstation had reported %v", unsolicited, got)
		}
		time.Sleep(500 * time.Millisecond) // the observations come on a goroutine of their own
		if n := polls.n.Load(); n != 1 {
			t.Errorf("unsolicited %t: %d integrity polls at startup", unsolicited, n)
		}
		_ = c.Close()
	}
}
