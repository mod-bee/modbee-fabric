// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package canlink is how a gateway connection reaches a CAN bus, for every protocol on one (the CAN and CANopen
// drivers): a Linux CAN interface through SocketCAN, or an slcan adapter on a serial port or behind a serial server
// (TCP), on otfabric's go-canbus. A connection's config bag holds a Link's fields.
package canlink

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/slcan"
	"github.com/otfabric/go-canbus/socketcan"
	"github.com/otfabric/go-canbus/socketcan/link"
)

// Link is the part of a connection's config bag that names its bus (edge-contract's CAN transport fields).
type Link struct {
	// Transport: "socketcan" (a Linux CAN interface), "serial" (an slcan adapter on a serial port) or "tcp" (slcan
	// over a TCP connection, to a serial server with the adapter behind it).
	Transport  string `json:"transport"`
	Interface  string `json:"interface"`
	SerialPort string `json:"serialPort"`
	BaudRate   int    `json:"baudRate"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	// Bitrate and DataBitrate: what an slcan adapter is set to (0: as it is). A SocketCAN interface's are the
	// operating system's, set when it is brought up, unless the CAN driver manages it.
	Bitrate     int `json:"bitrate"`
	DataBitrate int `json:"dataBitrate"`
}

// interfaceName is a Linux network interface name (IFNAMSIZ less its NUL).
var interfaceName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// Check trims the link's names, makes a blank transport SocketCAN, and says what is missing or wrong. frames is what
// the connection carries: classic, fd or xl (CAN XL on SocketCAN only).
func (l *Link) Check(frames string) error {
	l.Interface, l.SerialPort, l.Host = strings.TrimSpace(l.Interface), strings.TrimSpace(l.SerialPort), strings.TrimSpace(l.Host)
	switch l.Transport {
	case "", "socketcan":
		l.Transport = "socketcan"
		if l.Interface == "" {
			return errors.New("the CAN interface is not set (can0)")
		}
		if !interfaceName.MatchString(l.Interface) {
			return fmt.Errorf("%q is not a network interface name (can0, vcan0)", l.Interface)
		}
	case "serial":
		if l.SerialPort == "" {
			return errors.New("the slcan adapter's serial port is not set (/dev/ttyACM0, COM3)")
		}
	case "tcp":
		if l.Host == "" {
			return errors.New("the serial server's host is not set")
		}
		if l.Port < 1 || l.Port > 65535 {
			return fmt.Errorf("the serial server's port is 1 to 65535, not %d", l.Port)
		}
	default:
		return fmt.Errorf("transport is socketcan, serial or tcp, not %q", l.Transport)
	}
	if frames == "xl" && l.Transport != "socketcan" {
		return errors.New("CAN XL frames need a SocketCAN interface (an slcan adapter carries CAN and CAN FD)")
	}
	if l.Bitrate < 0 || l.DataBitrate < 0 {
		return errors.New("a bitrate is 0 (as it is) or more")
	}
	if l.Transport != "socketcan" {
		if _, ok := slcan.Bitrates[l.Bitrate]; l.Bitrate != 0 && !ok {
			return fmt.Errorf("an slcan adapter's bitrate is one of %s (or 0, as it is), not %d", rates(slcan.Bitrates), l.Bitrate)
		}
		if _, ok := slcan.DataBitrates[l.DataBitrate]; l.DataBitrate != 0 && !ok {
			return fmt.Errorf("an slcan adapter's data bitrate is one of %s (or 0, none), not %d", rates(slcan.DataBitrates), l.DataBitrate)
		}
	}
	return nil
}

func rates(m map[int]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, strconv.Itoa(k))
	}
	return strings.Join(out, ", ")
}

// SocketCAN says whether the link is a Linux CAN interface (whose presence the operating system tells).
func (l *Link) SocketCAN() bool { return l.Transport == "" || l.Transport == "socketcan" }

// Where is what the link is on, for messages.
func (l *Link) Where() string {
	switch l.Transport {
	case "serial":
		return "the slcan adapter on " + l.SerialPort
	case "tcp":
		return "the slcan adapter at " + l.Address()
	}
	return "the CAN interface " + l.Interface
}

// Address is the serial server's host and port, for a link over TCP.
func (l *Link) Address() string { return net.JoinHostPort(l.Host, strconv.Itoa(l.Port)) }

// ErrorFrames: every error frame the controller reports, for the bus's state and error counters.
var ErrorFrames = canbus.FilterSet{ErrorMask: canbus.ErrClassAll}

// Transports is how a link reaches its bus. The tests put go-canbus's in-process virtual bus in place of SocketCAN,
// and a pipe in place of a serial port.
var Transports = struct {
	SocketCAN func(name string, frames string) (canbus.Transport, error)
	Up        func(name string) error
	Serial    func(port string, baud int, cfg slcan.Config) (canbus.Transport, error)
	TCP       func(ctx context.Context, address string) (net.Conn, error)
}{
	SocketCAN: func(name string, frames string) (canbus.Transport, error) {
		opts := []socketcan.Option{socketcan.WithFilters(ErrorFrames)}
		switch frames {
		case "fd":
			opts = append(opts, socketcan.WithFD())
		case "xl":
			opts = append(opts, socketcan.WithFD(), socketcan.WithXL())
		}
		return socketcan.Open(name, opts...)
	},
	Up: InterfaceUp,
	Serial: func(port string, baud int, cfg slcan.Config) (canbus.Transport, error) {
		return slcan.Open(port, baud, cfg)
	},
	TCP: func(ctx context.Context, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	},
}

// InterfaceUp: the interface is there and up (a bus the gateway is on), or what to do about it.
func InterfaceUp(name string) error {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return fmt.Errorf("this gateway has no CAN interface %s (ip link show; a CAN adapter's driver names it can0): %w", name, err)
	}
	if iface.Flags&net.FlagUp == 0 {
		return fmt.Errorf("the CAN interface %s is down: bring it up at the bus's bitrate (ip link set %s up type can bitrate 250000)", name, name)
	}
	return nil
}

// Open reaches the bus the link names, carrying frames (classic, fd or xl); listenOnly opens an slcan adapter
// silent ("L").
func Open(ctx context.Context, l Link, frames string, listenOnly bool) (canbus.Transport, error) {
	sl := slcan.Config{Bitrate: l.Bitrate, DataBitrate: l.DataBitrate, ListenOnly: listenOnly}
	switch l.Transport {
	case "serial":
		sl.Name = l.SerialPort
		baud := l.BaudRate
		if baud == 0 {
			baud = 115200
		}
		t, err := Transports.Serial(l.SerialPort, baud, sl)
		if err != nil {
			return nil, fmt.Errorf("opening the slcan adapter on %s: %w", l.SerialPort, err)
		}
		return t, softErrorFrames(t)
	case "tcp":
		address := net.JoinHostPort(l.Host, strconv.Itoa(l.Port))
		nc, err := Transports.TCP(ctx, address)
		if err != nil {
			return nil, fmt.Errorf("connecting to the slcan adapter at %s: %w", address, err)
		}
		sl.Name = address
		t, err := slcan.New(nc, sl)
		if err != nil {
			return nil, fmt.Errorf("the slcan adapter at %s: %w", address, err)
		}
		return t, softErrorFrames(t)
	}
	if err := Transports.Up(l.Interface); err != nil {
		return nil, err
	}
	t, err := Transports.SocketCAN(l.Interface, frames)
	if err != nil {
		return nil, fmt.Errorf("opening the CAN interface %s: %w", l.Interface, err)
	}
	return t, nil
}

// softErrorFrames lets an slcan adapter's error and state records through as error frames.
func softErrorFrames(t canbus.Transport) error {
	if f, ok := t.(canbus.Filterer); ok {
		if err := f.SetFilters(ErrorFrames); err != nil {
			_ = t.Close()
			return err
		}
	}
	return nil
}

// Controller is what the operating system says of a SocketCAN interface's controller: its state and error counters
// (a virtual interface has none).
var Controller = func(name string) (state string, tx, rx int, ok bool) {
	i, err := link.Get(name)
	if err != nil || i.State == nil {
		return "", 0, 0, false
	}
	state = map[link.ControllerState]string{link.StateErrorActive: "active", link.StateErrorWarning: "warning",
		link.StateErrorPassive: "passive", link.StateBusOff: "bus-off", link.StateStopped: "stopped", link.StateSleeping: "sleeping"}[*i.State]
	if state == "" {
		state = strings.ToLower(i.State.String())
	}
	if i.ErrorCounters != nil {
		tx, rx = int(i.ErrorCounters.TX), int(i.ErrorCounters.RX)
	}
	return state, tx, rx, true
}

// Interfaces lists the gateway's SocketCAN interfaces (the tests list their own).
var Interfaces = link.List
