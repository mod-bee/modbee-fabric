// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"testing"
	"time"

	"github.com/otfabric/go-serial"
)

// Every serial setting of the connection reaches the port layer's config.
func TestPortConfigCarriesEverySetting(t *testing.T) {
	got := Config{
		SerialPort: "/dev/ttyS1", BaudRate: 0, CustomBaudRate: 250000, DataBits: 5, Parity: "odd", StopBits: 2,
		VerifySettings: true, UncheckedAddress: true, Lines: Lines{FlowControl: "xon-xoff", RS485: true, RS485RtsOnSend: "low",
			RS485RtsAfterSend: "high", RS485DelayBeforeSendMs: 3, RS485DelayAfterSendMs: 7, RS485RxDuringTx: true},
	}.portConfig()
	want := serial.Config{
		Address: "/dev/ttyS1", BaudRate: 250000, DataBits: serial.DataBits5, Parity: serial.ParityOdd, StopBits: serial.StopBits2, FlowControl: serial.FlowXONXOFF,
		Timeout: readPoll, VerifySettings: true, UncheckedAddress: true,
		RS485: serial.RS485Config{Enabled: true, RtsHighDuringSend: false, RtsHighAfterSend: true,
			DelayRtsBeforeSend: 3 * time.Millisecond, DelayRtsAfterSend: 7 * time.Millisecond, RxDuringTx: true},
	}
	if got != want {
		t.Errorf("port config\n got %+v\nwant %+v", got, want)
	}

	plain := Config{SerialPort: "COM3", BaudRate: 19200, Parity: "even"}.portConfig()
	if plain.BaudRate != 19200 || plain.DataBits != serial.DataBits8 || plain.Parity != serial.ParityEven || plain.StopBits != serial.StopBits1 ||
		plain.RS485.Enabled || plain.VerifySettings || plain.UncheckedAddress {
		t.Errorf("defaults: %+v", plain)
	}
	if b := (Config{SerialPort: "x"}).portConfig().BaudRate; b != 9600 {
		t.Errorf("no rate set: %d baud, not 9600", b)
	}
	// RS-485 with nothing else set: RTS high while sending, low after (the usual transceiver wiring).
	rs := Config{SerialPort: "x", Lines: Lines{RS485: true}}.portConfig().RS485
	if !rs.Enabled || !rs.RtsHighDuringSend || rs.RtsHighAfterSend || rs.RxDuringTx {
		t.Errorf("RS-485 defaults: %+v", rs)
	}
	// The RS-485 options stay off when RS-485 is.
	if off := (Config{SerialPort: "x", Lines: Lines{RS485DelayBeforeSendMs: 5, RS485RxDuringTx: true}}).portConfig().RS485; off != (serial.RS485Config{}) {
		t.Errorf("RS-485 off carries %+v", off)
	}
}

func TestPortConfigChecks(t *testing.T) {
	for name, c := range map[string]Config{
		"negative custom rate": {SerialPort: "x", CustomBaudRate: -1},
		"negative rate":        {SerialPort: "x", BaudRate: -9600},
		"4 data bits":          {SerialPort: "x", DataBits: 4},
		"9 data bits":          {SerialPort: "x", DataBits: 9},
		"3 stop bits":          {SerialPort: "x", StopBits: 3},
		"rts while sending":    {SerialPort: "x", Lines: Lines{RS485: true, RS485RtsOnSend: "toggle"}},
		"rts after sending":    {SerialPort: "x", Lines: Lines{RS485: true, RS485RtsAfterSend: "1"}},
		"negative delay":       {SerialPort: "x", Lines: Lines{RS485: true, RS485DelayBeforeSendMs: -1}},
		"delay past 100 ms":    {SerialPort: "x", Lines: Lines{RS485: true, RS485DelayAfterSendMs: int(maxRS485DelayMs + 1)}},
		"flow control":         {SerialPort: "x", Lines: Lines{FlowControl: "hardware"}},
		"rts-cts with rs485":   {SerialPort: "x", Lines: Lines{FlowControl: "rts-cts", RS485: true}},
		"rts on open, rts-cts": {SerialPort: "x", RTSOnOpen: "on", Lines: Lines{FlowControl: "rts-cts"}},
		"rts on open, rs485":   {SerialPort: "x", RTSOnOpen: "off", Lines: Lines{RS485: true}},
		"dtr on open, dtr-dsr": {SerialPort: "x", DTROnOpen: "on", Lines: Lines{FlowControl: "dtr-dsr"}},
		"dtr on open":          {SerialPort: "x", DTROnOpen: "high"},
	} {
		if _, err := c.check(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, c := range map[string]Config{
		"5 data bits":        {SerialPort: "x", DataBits: 5},
		"6 data bits":        {SerialPort: "x", DataBits: 6},
		"custom rate":        {SerialPort: "x", CustomBaudRate: 250000},
		"rs485 full":         {SerialPort: "x", Lines: Lines{RS485: true, RS485RtsOnSend: "high", RS485RtsAfterSend: "low", RS485DelayBeforeSendMs: 1, RS485DelayAfterSendMs: int(maxRS485DelayMs), RS485RxDuringTx: true}},
		"verify, unchecked":  {SerialPort: "CNCA0", VerifySettings: true, UncheckedAddress: true},
		"xon-xoff, rs485":    {SerialPort: "x", DTROnOpen: "on", Lines: Lines{FlowControl: "xon-xoff", RS485: true}},
		"rts-cts, dtr open":  {SerialPort: "x", DTROnOpen: "off", RTSOnOpen: "keep", Lines: Lines{FlowControl: "rts-cts"}},
		"xon-xoff, rts open": {SerialPort: "x", RTSOnOpen: "on", Lines: Lines{FlowControl: "xon-xoff"}},
	} {
		if _, err := c.check(); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}
