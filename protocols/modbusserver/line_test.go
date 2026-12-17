// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"errors"
	"strings"
	"testing"

	gomodbus "github.com/otfabric/go-modbus"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
)

// On the serial line a slave answers its own unit ids, stays silent for another slave's, and serves a broadcast (unit
// 0); a TCP client asking for a unit the gateway does not answer gets Gateway Path Unavailable.
func TestTheSerialLineIsSilentForAnotherSlave(t *testing.T) {
	s, _ := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	s.cmu.Lock()
	s.line = "/dev/ttyS9"
	s.cmu.Unlock()
	h := (*handler)(s)
	if _, err := h.begin("/dev/ttyS9", 1); err != nil {
		t.Fatalf("its own unit: %v", err)
	}
	if _, err := h.begin("/dev/ttyS9", 7); !errors.Is(err, gomodbus.ErrNoResponse) {
		t.Fatalf("another slave's unit: %v", err)
	}
	if _, err := h.begin("/dev/ttyS9", 0); err != nil {
		t.Fatalf("a broadcast: %v", err)
	}
	if _, err := h.begin("192.0.2.1:5000", 7); !errors.Is(err, gomodbus.ErrGWPathUnavailable) {
		t.Fatalf("a TCP client's unknown unit: %v", err)
	}
}

func TestALineThatCannotBeServedSaysWhy(t *testing.T) {
	s := New(&fakeCore{}, t.Logf)
	for line, want := range map[*SerialLine]string{
		{}:                               "no port",
		{Port: "/dev/x", Parity: "mark"}: "none, even or odd",
		{Port: "/dev/x", Lines: serialtext.Lines{FlowControl: "rts-cts", RS485: true}}:      "RS-485 mode drives RTS",
		{Port: "/dev/x", Lines: serialtext.Lines{RS485: true, RS485DelayBeforeSendMs: 101}}: "0 to 100 ms",
		{Port: "/nonexistent/ttyNONE", Lines: serialtext.Lines{FlowControl: "none"}}:        "cannot open the serial port /nonexistent/ttyNONE",
	} {
		if err := s.StartLine(*line); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", line, err, want)
		}
	}
}
