// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/link"
	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
)

// Line is the serial line of IEC 101, 102 and 103 (edge-contract iecSerialLine): a port on the gateway, or a serial
// server that carries the line's bytes over TCP unchanged. FT 1.2 frames and the link procedures run on it either way.
type Line struct {
	Transport  string `json:"transport"` // serial (default) or tcp
	SerialPort string `json:"serialPort"`
	BaudRate   int    `json:"baudRate"`
	DataBits   int    `json:"dataBits"`
	Parity     string `json:"parity"` // none, even (default) or odd
	StopBits   int    `json:"stopBits"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	// The serial port's flow control and RS-485 mode.
	serialtext.Lines
}

// LinkTiming is the link layer's timing (edge-contract iecLinkTiming).
type LinkTiming struct {
	LinkTimeoutMs int `json:"linkTimeoutMs"`
	// LinkRetries is how often an unanswered frame is sent again; 0 is none.
	LinkRetries *int `json:"linkRetries"`
	PollMs      int  `json:"pollMs"`
	FrameGapMs  int  `json:"frameGapMs"`
}

// readPoll is how long one read of a serial port waits before the reader loops.
const readPoll = 200 * time.Millisecond

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// Check is why the line's settings cannot open it, or nil.
func (l Line) Check() error {
	switch l.Transport {
	case "", "serial":
		if strings.TrimSpace(l.SerialPort) == "" {
			return errors.New("the serial port is not set")
		}
		if l.BaudRate < 0 {
			return errors.New("the baud rate must be a positive number")
		}
		if d := nonZero(l.DataBits, 8); d < 5 || d > 8 {
			return fmt.Errorf("%d data bits: 5 to 8", d)
		}
		switch l.Parity {
		case "", "none", "even", "odd":
		default:
			return fmt.Errorf("parity %q: none, even or odd", l.Parity)
		}
		if sb := nonZero(l.StopBits, 1); sb != 1 && sb != 2 {
			return fmt.Errorf("%d stop bits: 1 or 2", sb)
		}
		flow, err := l.Lines.Check()
		if err != nil {
			return err
		}
		if l.RS485 && flow == serial.FlowRTSCTS {
			return errors.New("RS-485 mode drives RTS: flow control RTS/CTS cannot be used with it")
		}
	case "tcp":
		if strings.TrimSpace(l.Host) == "" {
			return errors.New("the serial server's host is not set")
		}
		if l.Port < 1 || l.Port > 65535 {
			return errors.New("the serial server's port is 1 to 65535")
		}
	default:
		return fmt.Errorf("no line %q (serial or tcp)", l.Transport)
	}
	return nil
}

// Words name the line as a person reads it, in words the gateway translates.
func (l Line) Words() drv.Words {
	if l.Transport == "tcp" {
		return drv.Say("on the serial server {address}", "address", net.JoinHostPort(strings.TrimSpace(l.Host), strconv.Itoa(l.Port)))
	}
	return drv.Say("on the serial port {port} at {baud} baud", "port", l.SerialPort, "baud", nonZero(l.BaudRate, 9600))
}

// String names the line as a person reads it.
func (l Line) String() string {
	if l.Transport == "tcp" {
		return "serial server " + net.JoinHostPort(strings.TrimSpace(l.Host), strconv.Itoa(l.Port))
	}
	return fmt.Sprintf("serial port %s at %d baud", l.SerialPort, nonZero(l.BaudRate, 9600))
}

// Open opens the line: the serial port with its settings, or a TCP connection to the serial server.
func (l Line) Open(ctx context.Context) (io.ReadWriteCloser, error) {
	if l.Transport == "tcp" {
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(strings.TrimSpace(l.Host), strconv.Itoa(l.Port)))
		if err != nil {
			return nil, fmt.Errorf("cannot reach the serial server: %w", err)
		}
		return c, nil
	}
	cfg := &serial.Config{Address: l.SerialPort, BaudRate: serial.BaudRate(nonZero(l.BaudRate, 9600)),
		DataBits: serial.DataBits(nonZero(l.DataBits, 8)), StopBits: serial.StopBits1, Parity: serial.ParityEven, Timeout: readPoll}
	switch l.Parity {
	case "none":
		cfg.Parity = serial.ParityNone
	case "odd":
		cfg.Parity = serial.ParityOdd
	}
	if l.StopBits == 2 {
		cfg.StopBits = serial.StopBits2
	}
	l.Lines.Apply(cfg)
	p, err := serial.Open(cfg)
	if err != nil {
		return nil, fmt.Errorf("cannot open the serial port %s (does it exist, and is another program using it?): %w", l.SerialPort, err)
	}
	return quietPort{Port: p, check: &serialtext.LineCheck{Flow: cfg.FlowControl}}, nil
}

// Explain is err with what the line's serial port saw (a parity or framing error, a break, characters lost, CTS held
// low), when rw is a serial port Open opened; else err as it is.
func Explain(rw io.ReadWriteCloser, err error) error {
	if q, ok := rw.(quietPort); ok && err != nil {
		return q.check.Note(q.Port, err)
	}
	return err
}

// quietPort is a serial port whose read that finds nothing within its timeout reads again: the link layer's reader
// waits, and Close ends it.
type quietPort struct {
	serial.Port
	check *serialtext.LineCheck
}

func (q quietPort) Read(b []byte) (int, error) {
	for {
		n, err := q.Port.Read(b)
		if errors.Is(err, os.ErrDeadlineExceeded) && n == 0 {
			continue
		}
		return n, err
	}
}

// Link is the link layer's config these settings make (the address field size is the companion standard's).
func (t LinkTiming) Link() link.Config {
	c := link.Config{Timeout: time.Duration(t.LinkTimeoutMs) * time.Millisecond}
	if t.LinkRetries != nil {
		c.Retries = *t.LinkRetries
		if c.Retries == 0 {
			c.Retries = -1 // none: the library's zero is its default
		}
	}
	if t.FrameGapMs > 0 {
		c.FrameGap = time.Duration(t.FrameGapMs) * time.Millisecond
	}
	return c
}

// Poll is the pause between polls of a station with nothing to send; zero is the library's default.
func (t LinkTiming) Poll() time.Duration { return time.Duration(t.PollMs) * time.Millisecond }

// CheckTiming is why the link timing cannot be used, or nil.
func (t LinkTiming) CheckTiming() error {
	if t.LinkTimeoutMs < 0 || t.PollMs < 0 || t.FrameGapMs < 0 {
		return errors.New("the link's times are not negative")
	}
	if t.LinkRetries != nil && (*t.LinkRetries < 0 || *t.LinkRetries > 10) {
		return errors.New("link retries are 0 to 10")
	}
	return nil
}
