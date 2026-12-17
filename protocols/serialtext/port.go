// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/otfabric/go-serial"
)

// readPoll is how long one read of the port waits before the reader loops.
const readPoll = 300 * time.Millisecond

// maxRS485DelayMs is the longest RTS delay a Linux serial port keeps (the serial core's RS485_MAX_RTS_DELAY): it
// shortens a longer one without a word, so a longer setting is refused instead.
const maxRS485DelayMs = 100

// baud is the line's speed: the custom rate when one is given, else the listed rate, else 9600.
func (c Config) baud() int {
	if c.CustomBaudRate > 0 {
		return c.CustomBaudRate
	}
	return nonZero(c.BaudRate, 9600)
}

// checkPort checks the serial port's settings, in the words of the connection's fields.
func (c Config) checkPort() error {
	if strings.TrimSpace(c.SerialPort) == "" {
		return errors.New("the serial port is not set")
	}
	if c.BaudRate < 0 || c.CustomBaudRate < 0 {
		return errors.New("the baud rate must be a positive number")
	}
	if d := nonZero(c.DataBits, 8); d < 5 || d > 8 {
		return fmt.Errorf("%d data bits: 5 to 8", d)
	}
	switch c.Parity {
	case "", "none", "even", "odd":
	default:
		return fmt.Errorf("parity %q: none, even or odd", c.Parity)
	}
	if sb := nonZero(c.StopBits, 1); sb != 1 && sb != 2 {
		return fmt.Errorf("%d stop bits: 1 or 2", sb)
	}
	flow, err := c.Lines.Check()
	if err != nil {
		return err
	}
	for _, l := range []struct{ name, v string }{{"DTR", c.DTROnOpen}, {"RTS", c.RTSOnOpen}} {
		switch l.v {
		case "", "keep", "on", "off":
		default:
			return fmt.Errorf("%s when the port opens %q: keep, on or off", l.name, l.v)
		}
	}
	if set := c.RTSOnOpen == "on" || c.RTSOnOpen == "off"; set && (flow == serial.FlowRTSCTS || c.RS485) {
		return errors.New("RTS when the port opens: RTS/CTS flow control or RS-485 mode drives RTS")
	}
	if set := c.DTROnOpen == "on" || c.DTROnOpen == "off"; set && flow == serial.FlowDTRDSR {
		return errors.New("DTR when the port opens: DTR/DSR flow control drives DTR")
	}
	cfg := c.portConfig()
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("the serial port's settings: %w", err)
	}
	return nil
}

// portConfig is the port layer's config for the connection's serial settings.
func (c Config) portConfig() serial.Config {
	cfg := serial.Config{
		Address:          c.SerialPort,
		BaudRate:         serial.BaudRate(c.baud()),
		DataBits:         serial.DataBits(nonZero(c.DataBits, 8)),
		StopBits:         serial.StopBits1,
		Parity:           serial.ParityNone,
		Timeout:          readPoll,
		VerifySettings:   c.VerifySettings,
		UncheckedAddress: c.UncheckedAddress,
	}
	switch c.Parity {
	case "even":
		cfg.Parity = serial.ParityEven
	case "odd":
		cfg.Parity = serial.ParityOdd
	}
	if c.StopBits == 2 {
		cfg.StopBits = serial.StopBits2
	}
	c.Lines.Apply(&cfg)
	return cfg
}

// openPort opens the gateway's serial port with the connection's settings.
func openPort(s *settings) (io.ReadWriteCloser, error) {
	cfg := s.portConfig()
	p, err := serial.Open(&cfg)
	if err == nil {
		return quietPort{p}, nil
	}
	var ce *serial.ConfigError
	var se *os.SyscallError
	switch {
	case serial.IsUnsupportedBaudRate(err):
		return nil, fmt.Errorf("the gateway's system cannot set %d baud on %s: %w", s.baud(), s.SerialPort, err)
	case s.FlowControl == string(serial.FlowDTRDSR) && (errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EINVAL)):
		return nil, fmt.Errorf("the serial port %s has no modem lines to read DSR from, which DTR/DSR flow control needs: %w", s.SerialPort, err)
	case s.RS485 && errors.Is(err, serial.ErrUnsupportedPlatform):
		return nil, fmt.Errorf("RS-485 mode needs a Linux gateway (%s): %w", s.SerialPort, err)
	case s.VerifySettings && errors.As(err, &ce):
		return nil, fmt.Errorf("the serial port %s did not take its settings (%s): %w", s.SerialPort, ce.Field, err)
	case s.RS485 && errors.As(err, &se) && strings.Contains(se.Syscall, "RS485"):
		return nil, fmt.Errorf("the serial port %s refused RS-485 mode (does its driver support it?): %w", s.SerialPort, err)
	}
	return nil, fmt.Errorf("cannot open the serial port %s (does it exist, and is another program using it?): %w", s.SerialPort, err)
}

// quietPort is a serial port whose read that finds nothing within its timeout returns 0 bytes: the reader loops, and
// Close ends it.
type quietPort struct{ serial.Port }

// modemLines is the port's modem lines (every port the port layer opens has them).
func (q quietPort) modemLines() serial.ModemLines {
	m, _ := q.Port.(serial.ModemLines)
	return m
}

func (q quietPort) Read(b []byte) (int, error) {
	n, err := q.Port.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, nil
	}
	return n, err
}
