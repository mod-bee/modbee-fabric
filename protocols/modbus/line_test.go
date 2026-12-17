// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-serial"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
)

func TestDevicesOnOnePortShareALine(t *testing.T) {
	unit := func(n int) *int { return &n }
	key := func(cfg Config) string {
		e, _, err := RTU().endpoint(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return e.key()
	}
	port := func(p string, u int) Config { return Config{SerialPort: p, UnitID: unit(u), BaudRate: 9600} }
	a := key(port("/dev/ttyUSB0", 1))
	if a != key(port("/dev/ttyUSB0", 7)) {
		t.Fatal("one port, two units: two lines")
	}
	if a == key(port("/dev/ttyUSB1", 1)) {
		t.Fatal("two ports must be two lines")
	}
	ascii := port("/dev/ttyUSB0", 1)
	ascii.Framing = "ascii"
	if a == key(ascii) {
		t.Fatal("RTU and ASCII framing on one port are not one line")
	}
	// Each device's own timeout does not make it a line of its own: one port is opened once.
	slow := port("/dev/ttyUSB0", 3)
	slow.TimeoutMs = 900
	if a != key(slow) {
		t.Fatal("two timeouts on one port opened it twice")
	}
	other := port("/dev/ttyUSB0", 1)
	other.BaudRate = 19200
	if a == key(other) {
		t.Fatal("two speeds on one port are not one line")
	}
}

func TestAUnitIdAndFramingADeviceCanHave(t *testing.T) {
	unit := func(n int) *int { return &n }
	for _, c := range []struct {
		p    *Protocol
		cfg  Config
		want string // "" = accepted
	}{
		{TCP(), Config{Host: "10.0.0.5", UnitID: unit(0)}, ""},
		{TCP(), Config{Host: "10.0.0.5", UnitID: unit(255)}, ""},
		{TCP(), Config{Host: "10.0.0.5", UnitID: unit(256)}, "0 to 255"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", UnitID: unit(0)}, "1 to 247"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", UnitID: unit(248)}, "1 to 247"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", UnitID: unit(247)}, ""},
		{RTU(), Config{Transport: "tcp", Host: "10.0.0.5", UnitID: unit(0)}, ""},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", DataBits: 7}, "8 data bits"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Framing: "ascii", DataBits: 7}, ""},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Parity: "mark"}, "not a parity"},
		{RTU(), Config{Transport: "udp", Host: "10.0.0.5", UnitID: unit(0)}, ""},
		{RTU(), Config{Transport: "udp", Host: "10.0.0.5", Framing: "ascii"}, "carries RTU framing"},
		{RTU(), Config{Transport: "radio", Host: "10.0.0.5"}, "not a line"},
		{TCP(), Config{Host: "10.0.0.5", Transport: "serial"}, "not a transport"},
		{TCP(), Config{Host: "10.0.0.5", Transport: "tls"}, "Security needs"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Lines: serialtext.Lines{FlowControl: "rts"}}, "flow control"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Lines: serialtext.Lines{FlowControl: "rts-cts", RS485: true}}, "RS-485 mode drives RTS"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Lines: serialtext.Lines{RS485: true, RS485DelayAfterSendMs: -1}}, "0 to"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0", Lines: serialtext.Lines{FlowControl: "xon-xoff", RS485: true}}, ""},
	} {
		_, _, err := c.p.endpoint(c.cfg)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s %+v: %v (want %q)", c.p.typ, c.cfg, err, c.want)
		}
	}
}

// A connection's line goes where go-modbus expects it: TCP or UDP, RTU or ASCII on a serial port, or tunnelled
// through a serial server over TCP (either framing) or UDP (RTU).
func TestALineGoesWhereTheConfigSays(t *testing.T) {
	for _, c := range []struct {
		p    *Protocol
		cfg  Config
		want string
	}{
		{TCP(), Config{Host: "10.0.0.5"}, "tcp://10.0.0.5:502"},
		{TCP(), Config{Host: "10.0.0.5", Port: 5020}, "tcp://10.0.0.5:5020"},
		{RTU(), Config{SerialPort: "/dev/ttyUSB0"}, "rtu:///dev/ttyUSB0"},
		{RTU(), Config{SerialPort: "COM3", Framing: "ascii", DataBits: 7}, "ascii://COM3"},
		{RTU(), Config{Transport: "tcp", Host: "10.0.0.9", Port: 4001}, "rtuovertcp://10.0.0.9:4001"},
		{RTU(), Config{Transport: "tcp", Host: "10.0.0.9", Framing: "ascii"}, "asciiovertcp://10.0.0.9:502"},
		{RTU(), Config{Transport: "udp", Host: "10.0.0.9", Port: 4001}, "rtuoverudp://10.0.0.9:4001"},
		{TCP(), Config{Host: "10.0.0.5", Transport: "udp"}, "udp://10.0.0.5:502"},
	} {
		e, _, err := c.p.endpoint(c.cfg)
		if err != nil || e.url != c.want {
			t.Errorf("%+v: %q, %v (want %q)", c.cfg, e.url, err, c.want)
		}
	}
}

// A serial line's flow control and RS-485 mode reach the port, and a port with other control lines is a line of its
// own.
func TestASerialLinesControlLinesReachThePort(t *testing.T) {
	cfg := Config{SerialPort: "/dev/ttyUSB0", Lines: serialtext.Lines{FlowControl: "xon-xoff", RS485: true, RS485RtsOnSend: "low",
		RS485RtsAfterSend: "high", RS485DelayBeforeSendMs: 2, RS485DelayAfterSendMs: 3, RS485RxDuringTx: true}}
	e, _, err := RTU().endpoint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := serial.RS485Config{Enabled: true, RtsHighDuringSend: false, RtsHighAfterSend: true, DelayRtsBeforeSend: 2 * time.Millisecond,
		DelayRtsAfterSend: 3 * time.Millisecond, RxDuringTx: true}
	if e.flow != serial.FlowXONXOFF || e.rs485 != want {
		t.Fatalf("flow %q, RS-485 %+v", e.flow, e.rs485)
	}
	plain, _, _ := RTU().endpoint(Config{SerialPort: "/dev/ttyUSB0"})
	if plain.flow != "" || plain.rs485.Enabled || plain.key() == e.key() {
		t.Fatalf("a plain port: flow %q, RS-485 %+v, one line with the RS-485 port: %v", plain.flow, plain.rs485, plain.key() == e.key())
	}
}
