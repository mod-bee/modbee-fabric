// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
)

// The protocols on a serial port of the controller (DNP3 on a serial line, IEC 60870-5-101 and -103): the node is on
// a serial interface of the IDE's target (ifaceKind "serial"), and the runtime gives the device of that interface
// (serialPort, from [serial] of runtime.toml, the IDE's runtime settings or --serial). The line's settings (baud rate,
// parity, data and stop bits, flow control, RS-485) are the node's own settings, with the drivers' keys.
//
// The masters are client roles of the gateway's drivers: one device under the protocol on a serial port (the drivers
// talk to one station on a line), its connection's transport and port set here; on the network each device is a
// station behind a serial device server (TCP, its host and port).
func init() {
	for id, typ := range map[string]string{
		"iec101-master": "iec-101",
		"iec103-master": "iec-103",
	} {
		plc.Register(id, func(env plc.Env) plc.Role { return newClient(env, typ) })
	}
	shapes["dnp3"] = dnp3Line
	shapes["iec-101"] = iecLine
	shapes["iec-103"] = iecLine
}

// onSerial tells whether a node is on a serial port of the controller.
func onSerial(n *plc.Node) bool { return n.IfaceKind == "serial" || n.SerialPort != "" }

// serialPortOf is the device of a node's serial interface, or why there is none.
func serialPortOf(n *plc.Node) (string, error) {
	if n.SerialPort != "" {
		return n.SerialPort, nil
	}
	return "", fmt.Errorf("the controller has no device for %s: give it one in the runtime settings (the controller's "+
		"Device page, Runtime (advanced), Serial ports), in [serial] of runtime.toml, or with --serial %s=/dev/ttyUSB0", n.Iface, n.Iface)
}

// lineSettings are a serial line's settings as a node has them (the drivers' keys): 0 or "" takes the default the
// role gives.
type lineSettings struct {
	BaudRate int    `json:"baudRate"`
	DataBits int    `json:"dataBits"`
	Parity   string `json:"parity"`
	StopBits int    `json:"stopBits"`
	serialtext.Lines
}

// check is why the line's settings cannot open a port, or nil (the drivers check them again).
func (l lineSettings) check() error {
	if l.BaudRate < 0 {
		return errors.New("the baud rate must be a positive number")
	}
	switch l.Parity {
	case "", "none", "even", "odd":
	default:
		return fmt.Errorf("parity %q: none, even or odd", l.Parity)
	}
	if _, err := l.Lines.Check(); err != nil {
		return err
	}
	return nil
}

// iecLine is an IEC 60870-5 serial line (101, 103) on the node's serial port.
func (l lineSettings) iecLine(port string) iec60870.Line {
	return iec60870.Line{Transport: "serial", SerialPort: port, BaudRate: l.BaudRate, DataBits: l.DataBits, Parity: l.Parity,
		StopBits: l.StopBits, Lines: l.Lines}
}

// dnp3Line: a DNP3 outstation on a serial port is reached over that port; on the network, by TCP or UDP (a serial
// line belongs on a serial interface, whose device the runtime knows).
func dnp3Line(cfg map[string]json.RawMessage, d *plc.Node) error {
	if !onSerial(d) {
		var t string
		_ = json.Unmarshal(cfg["transport"], &t)
		if t == "serial" {
			return errors.New("a DNP3 outstation on a serial line: put the DNP3 master on a serial interface of the controller")
		}
		return nil
	}
	return serialConn(cfg, d)
}

// iecLine: an IEC 101 or 103 station is on the node's serial port, or on the network behind a serial device server
// (the line's bytes over TCP, at the device's host and port).
func iecLine(cfg map[string]json.RawMessage, d *plc.Node) error {
	if !onSerial(d) {
		var t string
		_ = json.Unmarshal(cfg["transport"], &t)
		if t == "serial" {
			return errors.New("a station on a serial line: put the master on a serial interface of the controller")
		}
		cfg["transport"], _ = json.Marshal("tcp")
		delete(cfg, "serialPort")
		return nil
	}
	return serialConn(cfg, d)
}

// serialConn sets a driver's connection to the serial port of the node's interface.
func serialConn(cfg map[string]json.RawMessage, d *plc.Node) error {
	port, err := serialPortOf(d)
	if err != nil {
		return err
	}
	cfg["transport"], _ = json.Marshal("serial")
	cfg["serialPort"], _ = json.Marshal(port)
	return nil
}
