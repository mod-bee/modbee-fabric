// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"errors"
	"strings"
	"testing"

	"github.com/otfabric/go-serial"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
)

// A serial line's flow control and RS-485 settings are checked in the words of their fields.
func TestLineCheckTheControlLines(t *testing.T) {
	for name, c := range map[string]struct {
		lines serialtext.Lines
		want  string
	}{
		"none":             {serialtext.Lines{}, ""},
		"rts-cts":          {serialtext.Lines{FlowControl: "rts-cts"}, ""},
		"rs485":            {serialtext.Lines{RS485: true, RS485DelayBeforeSendMs: 5}, ""},
		"unknown flow":     {serialtext.Lines{FlowControl: "both"}, "none, rts-cts, dtr-dsr or xon-xoff"},
		"rs485 and rtscts": {serialtext.Lines{FlowControl: "rts-cts", RS485: true}, "RS-485 mode drives RTS"},
		"long delay":       {serialtext.Lines{RS485: true, RS485DelayAfterSendMs: 101}, "0 to 100 ms"},
	} {
		err := Line{SerialPort: "/dev/ttyS0", Lines: c.lines}.Check()
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// flaggedPort is a serial port whose receiver flagged a break.
type flaggedPort struct{ serial.Port }

func (flaggedPort) LineErrors() (serial.LineErrors, error) { return serial.LineErrors{Break: 1}, nil }

// A failed link on a serial port says what the port saw; on a serial server it is the error as it is.
func TestExplainSaysWhatTheSerialPortSaw(t *testing.T) {
	down := errors.New("the station stopped answering on its link")
	rw := quietPort{Port: flaggedPort{}, check: &serialtext.LineCheck{}}
	if err := Explain(rw, down); !errors.Is(err, down) || !strings.Contains(err.Error(), "a break arrived") {
		t.Fatalf("%v", err)
	}
	if err := Explain(nil, down); err != down {
		t.Fatalf("not a serial port: %v", err)
	}
}
