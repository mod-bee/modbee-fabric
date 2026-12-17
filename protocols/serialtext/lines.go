// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"fmt"
	"time"

	"github.com/otfabric/go-serial"
)

// Lines are the settings of a serial port's control lines that a serial connection of any protocol may name (the
// same fields in each connection's config bag): flow control, and RS-485 mode, in which the port's driver switches
// the transmitter with RTS around each send.
type Lines struct {
	FlowControl            string `json:"flowControl"` // none | rts-cts | dtr-dsr | xon-xoff
	RS485                  bool   `json:"rs485"`
	RS485RtsOnSend         string `json:"rs485RtsOnSend"`    // high | low
	RS485RtsAfterSend      string `json:"rs485RtsAfterSend"` // low | high
	RS485DelayBeforeSendMs int    `json:"rs485DelayBeforeSendMs"`
	RS485DelayAfterSendMs  int    `json:"rs485DelayAfterSendMs"`
	RS485RxDuringTx        bool   `json:"rs485RxDuringTx"`
}

// Check checks the lines' settings, in the words of the connection's fields, and returns the flow control they name.
func (l Lines) Check() (serial.FlowControl, error) {
	flow, err := serial.ParseFlowControl(l.FlowControl)
	if err != nil {
		return "", fmt.Errorf("flow control %q: none, rts-cts, dtr-dsr or xon-xoff", l.FlowControl)
	}
	switch l.RS485RtsOnSend {
	case "", "high", "low":
	default:
		return "", fmt.Errorf("RTS while sending %q: high or low", l.RS485RtsOnSend)
	}
	switch l.RS485RtsAfterSend {
	case "", "high", "low":
	default:
		return "", fmt.Errorf("RTS after sending %q: high or low", l.RS485RtsAfterSend)
	}
	for _, d := range []struct {
		what string
		ms   int
	}{{"RTS delay before sending", l.RS485DelayBeforeSendMs}, {"RTS delay after sending", l.RS485DelayAfterSendMs}} {
		if d.ms < 0 || int64(d.ms) > maxRS485DelayMs {
			return "", fmt.Errorf("%s: 0 to %d ms", d.what, maxRS485DelayMs)
		}
	}
	return flow, nil
}

// Apply sets the lines' settings on the port layer's config.
func (l Lines) Apply(cfg *serial.Config) {
	cfg.FlowControl = serial.FlowControl(l.FlowControl)
	if !l.RS485 {
		return
	}
	cfg.RS485 = serial.RS485Config{
		Enabled:            true,
		RtsHighDuringSend:  l.RS485RtsOnSend != "low",
		RtsHighAfterSend:   l.RS485RtsAfterSend == "high",
		DelayRtsBeforeSend: time.Duration(l.RS485DelayBeforeSendMs) * time.Millisecond,
		DelayRtsAfterSend:  time.Duration(l.RS485DelayAfterSendMs) * time.Millisecond,
		RxDuringTx:         l.RS485RxDuringTx,
	}
}
