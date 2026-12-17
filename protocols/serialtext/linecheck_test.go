// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"errors"
	"strings"
	"testing"

	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// countingPort is a serial port whose receiver counts and CTS the test sets.
type countingPort struct {
	serial.Port
	errs serial.LineErrors
	cts  bool
	dsr  bool
}

func (p *countingPort) LineErrors() (serial.LineErrors, error) { return p.errs, nil }
func (p *countingPort) ModemStatus() (serial.ModemStatus, error) {
	return serial.ModemStatus{CTS: p.cts, DSR: p.dsr}, nil
}
func (p *countingPort) SetDTR(bool) error { return nil }
func (p *countingPort) SetRTS(bool) error { return nil }

func TestLineCheckSaysWhatThePortSaw(t *testing.T) {
	timeout := errors.New("modbus: request timed out")
	p := &countingPort{cts: true}
	c := &LineCheck{Flow: serial.FlowRTSCTS}

	p.errs.Parity = 2 // flagged during an exchange that went well: not the next one's
	if err := c.Note(p, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Note(p, timeout); err != timeout {
		t.Fatalf("nothing new flagged: %v", err)
	}
	p.errs.Parity, p.errs.Break = 3, 1
	err := c.Note(p, timeout)
	if !errors.Is(err, timeout) || err.Error() != "1 character arrived with a parity error: the port's parity or baud rate is not the device's; "+
		"a break arrived: the line was held at space, by a device that restarted, a loose cable or a much lower baud rate (modbus: request timed out)" {
		t.Fatalf("%v", err)
	}
	var problem *drv.Problem
	if !errors.As(err, &problem) || problem.Key != "serial-parity" || problem.Values["count"] != "1" {
		t.Fatalf("the gateway words it by key: %+v", problem)
	}
	p.cts = false
	err = c.Note(p, timeout)
	if !strings.HasPrefix(err.Error(), "the device holds CTS low") || !errors.As(err, &problem) || problem.Key != "serial-cts-low" {
		t.Fatalf("CTS low: %v", err)
	}
	if err := (&LineCheck{}).Note(&countingPort{}, timeout); err != timeout {
		t.Fatalf("CTS is a reason only under RTS/CTS: %v", err)
	}
	dsr := &LineCheck{Flow: serial.FlowDTRDSR}
	if err := dsr.Note(&countingPort{dsr: true}, timeout); err != timeout {
		t.Fatalf("DSR high is no reason: %v", err)
	}
	err = dsr.Note(&countingPort{cts: true}, timeout)
	if !strings.HasPrefix(err.Error(), "the device holds DSR low: under flow control DTR/DSR") || !errors.As(err, &problem) || problem.Key != "serial-dsr-low" {
		t.Fatalf("DSR low: %v", err)
	}
	if err := c.Note(nil, timeout); err != timeout {
		t.Fatal("no port: the error as it is")
	}
}

func TestLineWords(t *testing.T) {
	for _, c := range []struct {
		e    serial.LineErrors
		want string
	}{
		{serial.LineErrors{}, ""},
		{serial.LineErrors{Framing: 4}, "4 characters arrived with a framing error"},
		{serial.LineErrors{Overrun: 1}, "1 character was lost"},
		{serial.LineErrors{Overrun: 1, BufferOverrun: 2}, "3 characters were lost"},
	} {
		if got := LineWords(c.e, ""); !strings.HasPrefix(got, c.want) || (c.want == "") != (got == "") {
			t.Errorf("%+v: %q", c.e, got)
		}
	}
}
