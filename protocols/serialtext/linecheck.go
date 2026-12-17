// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// LineCheck says, when an exchange on a serial port failed, what the port itself saw: the characters its receiver
// flagged since the exchange before (a parity or framing error, a break, characters lost) and, under RTS/CTS or
// DTR/DSR flow control, a CTS or DSR the device holds low. A protocol sees only a broken or missing answer; these are its causes in a
// person's words. One LineCheck serves one open port, whichever connections share it.
type LineCheck struct {
	mu   sync.Mutex
	last serial.LineErrors
	// Flow is the port's flow control.
	Flow serial.FlowControl
}

// Note takes an exchange's outcome on port p: a success moves the count on (what was flagged before is not this
// exchange's), a failure comes back with what the port saw, in words. Without a port, or a port that says nothing,
// err comes back as it is.
func (c *LineCheck) Note(p serial.Port, err error) error {
	if p == nil {
		return err
	}
	var flagged serial.LineErrors
	if lc, ok := p.(serial.LineErrorCounter); ok {
		if now, cerr := lc.LineErrors(); cerr == nil {
			c.mu.Lock()
			flagged = now.Sub(c.last)
			c.last = now
			c.mu.Unlock()
		}
	}
	if err == nil {
		return nil
	}
	var held serial.FlowControl
	if c.Flow == serial.FlowRTSCTS || c.Flow == serial.FlowDTRDSR {
		if ml, ok := p.(serial.ModemLines); ok {
			if st, merr := ml.ModemStatus(); merr == nil && (c.Flow == serial.FlowRTSCTS && !st.CTS || c.Flow == serial.FlowDTRDSR && !st.DSR) {
				held = c.Flow
			}
		}
	}
	words := LineWords(flagged, held)
	if words == "" {
		return err
	}
	key, n := lineProblem(flagged, held)
	return &drv.Problem{Key: key, Values: map[string]string{"count": strconv.FormatUint(n, 10)}, Err: &LineError{Words: words, Err: err}}
}

// lineProblem is the message key the gateway words a line's first cause with (driver.Problem), and its count.
func lineProblem(e serial.LineErrors, held serial.FlowControl) (string, uint64) {
	switch {
	case e.Parity > 0:
		return "serial-parity", e.Parity
	case e.Framing > 0:
		return "serial-framing", e.Framing
	case e.Break > 0:
		return "serial-break", e.Break
	case e.Overrun+e.BufferOverrun > 0:
		return "serial-lost", e.Overrun + e.BufferOverrun
	}
	if held == serial.FlowDTRDSR {
		return "serial-dsr-low", 0
	}
	return "serial-cts-low", 0
}

// LineError is a failed exchange with what the serial port saw.
type LineError struct {
	Words string
	Err   error
}

func (e *LineError) Error() string { return e.Words + " (" + e.Err.Error() + ")" }
func (e *LineError) Unwrap() error { return e.Err }

// LineWords is what a port's flagged characters and, under the flow control held, a CTS or DSR the device holds low
// mean, as a person reads it ("" for nothing).
func LineWords(e serial.LineErrors, held serial.FlowControl) string {
	var says []string
	chars := func(n uint64) string {
		if n == 1 {
			return "1 character"
		}
		return fmt.Sprintf("%d characters", n)
	}
	if e.Parity > 0 {
		says = append(says, fmt.Sprintf("%s arrived with a parity error: the port's parity or baud rate is not the device's", chars(e.Parity)))
	}
	if e.Framing > 0 {
		says = append(says, fmt.Sprintf("%s arrived with a framing error: the port's baud rate or data bits are not the device's, or the line is noisy", chars(e.Framing)))
	}
	if e.Break > 0 {
		says = append(says, "a break arrived: the line was held at space, by a device that restarted, a loose cable or a much lower baud rate")
	}
	if lost := e.Overrun + e.BufferOverrun; lost > 0 {
		verb := "were"
		if lost == 1 {
			verb = "was"
		}
		says = append(says, fmt.Sprintf("%s %s lost: the port did not keep up with the line", chars(lost), verb))
	}
	switch held {
	case serial.FlowRTSCTS:
		says = append(says, "the device holds CTS low: under flow control RTS/CTS the gateway sends nothing until the device raises it")
	case serial.FlowDTRDSR:
		says = append(says, "the device holds DSR low: under flow control DTR/DSR the gateway sends nothing until the device raises it")
	}
	if len(says) == 0 {
		return ""
	}
	return strings.Join(says, "; ")
}
