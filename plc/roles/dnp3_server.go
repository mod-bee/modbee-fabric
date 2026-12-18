// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"

	"github.com/otfabric/go-dnp3/app"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/mod-bee/modbee-fabric/protocols/dnp3server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The controller as a DNP3 outstation (protocol dnp3-outstation, IEEE 1815 over TCP or UDP on the network, or on a
// serial port of the controller): the program's variables as binary inputs, analog inputs, counters and octet strings
// a master polls and receives as events; its controls (CROB, analog output block) and octet string writes into the
// variables the list lets be written.
func init() {
	registerServer("dnp3-outstation", serverKind{start: dnp3Start, again: dnp3Again})
}

type dnp3Settings struct {
	Port            int      `json:"port"`
	Transport       string   `json:"transport"`
	Address         int      `json:"address"`
	Masters         []int    `json:"masters"`
	Allow           []string `json:"allow"`
	SelfAddress     bool     `json:"selfAddress"`
	LinkConfirmed   bool     `json:"linkConfirmed"`
	Unsolicited     bool     `json:"unsolicited"`
	TimeSyncMinutes int      `json:"timeSyncMinutes"`
	EventLimit      int      `json:"eventLimit"`
	// the serial line, on a serial port (9600 baud, 8 data bits, no parity, 1 stop bit by default)
	lineSettings
}

type dnp3Row struct {
	Type            string  `json:"type"`
	Index           uint32  `json:"index"`
	Class           *int    `json:"class"`
	StaticVariation int     `json:"staticVariation"`
	EventVariation  int     `json:"eventVariation"`
	Deadband        float64 `json:"deadband"`
	Frozen          bool    `json:"frozen"`
}

// dnp3Variations: a point type's static and event variations, the first of each what a row gets by default (the
// gateway's TYPE_RULES).
var dnp3Variations = map[string][2]int{
	"binary-input": {2, 2}, "double-bit": {2, 2}, "binary-output": {2, 2}, "counter": {1, 5},
	"analog-input": {5, 7}, "analog-output": {3, 7}, "octet-string": {0, 0},
}

type dnp3Writer struct{ t *tags }

func (w dnp3Writer) Write(_ context.Context, tagID string, v any, client string) (*northbound.Value, app.CommandStatus, error) {
	if err := w.t.write(tagID, v, client); err != nil {
		return nil, app.StatusNotAuthorized, err
	}
	return nil, app.StatusSuccess, nil
}

type dnp3Serving struct {
	*dnp3server.Server
	port      int
	transport string
}

func (s *dnp3Serving) view() any { return s.Status() }
func (s *dnp3Serving) Stop()     { s.Close() }

func dnp3Config(n *plc.Node) (dnp3Settings, dnp3server.Config, []plc.Var, map[string]bool, error) {
	set := dnp3Settings{Port: 20000, Transport: "tcp", Address: 10, EventLimit: 100, Unsolicited: true}
	if err := n.SettingsInto(&set); err != nil {
		return set, dnp3server.Config{}, nil, nil, err
	}
	var line dnp3.SerialLine
	switch {
	case onSerial(n):
		// on a serial port: its line, no TCP or UDP port and no masters' IP addresses
		port, err := serialPortOf(n)
		if err != nil {
			return set, dnp3server.Config{}, nil, nil, err
		}
		if err := set.lineSettings.check(); err != nil {
			return set, dnp3server.Config{}, nil, nil, err
		}
		l := set.lineSettings
		line = dnp3.SerialLine{Port: port, BaudRate: l.BaudRate, DataBits: l.DataBits, Parity: l.Parity, StopBits: l.StopBits, Lines: l.Lines}
		set.Transport, set.Port, set.Allow = "serial", 0, nil
	case set.Transport == "serial":
		return set, dnp3server.Config{}, nil, nil, fmt.Errorf("a DNP3 outstation on a serial line: put it on a serial interface of the controller")
	}
	rows, base, err := rowsOf[dnp3Row](n, "points")
	if err != nil {
		return set, dnp3server.Config{}, nil, nil, err
	}
	cfg := dnp3server.Config{Version: 1, Transport: set.Transport, Serial: line, Address: set.Address, Masters: set.Masters, Allow: set.Allow,
		SelfAddress: set.SelfAddress, LinkConfirmed: set.LinkConfirmed, TimeSyncMinutes: set.TimeSyncMinutes, EventLimit: set.EventLimit,
		// unsolicited supported, each class reported once the master enables it (IEEE 1815-2012 5.1.1.1.1 Rule 3)
		Unsolicited: dnp3server.Unsolicited{Enabled: set.Unsolicited, Retries: 3},
		Identity:    dnp3server.Identity{Name: "ModBee PLC"}}
	for i, r := range rows {
		v := base[i].Variable
		class := dataClass(v.Type)
		typ := r.Type
		if typ == "" || typ == "auto" {
			typ = map[string]string{"bool": "binary-input", "int": "analog-input", "float": "analog-input", "string": "octet-string"}[class]
			if base[i].Access == "readwrite" {
				typ = map[string]string{"bool": "binary-output", "int": "analog-output", "float": "analog-output", "string": "octet-string"}[class]
			}
		}
		vars, ok := dnp3Variations[typ]
		if !ok {
			return set, cfg, nil, nil, fmt.Errorf("%s: %q is not a DNP3 point type", v.Name, typ)
		}
		sv, ev := r.StaticVariation, r.EventVariation
		if class == "int" && (typ == "analog-input" || typ == "analog-output") {
			vars = [2]int{1, 3} // 32-bit integers with flags (with time for the events)
		}
		if sv == 0 {
			sv = vars[0]
		}
		if ev == 0 {
			ev = vars[1]
		}
		cl := 1
		if r.Class != nil {
			cl = *r.Class
		}
		cfg.Points = append(cfg.Points, dnp3server.Point{TagID: v.Name, Path: v.Name, DataType: class, Type: typ, Index: r.Index,
			Class: cl, StaticVariation: sv, EventVariation: ev, Deadband: r.Deadband, Frozen: r.Frozen,
			Writable: base[i].Access == "readwrite"})
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

func dnp3Start(_ context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := dnp3Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := dnp3server.New(dnp3Writer{t}, set.Port, logf)
	if err := s.SetConfig(cfg); err != nil {
		s.Close()
		return nil, nil, nil, err
	}
	if set.Transport == "serial" {
		logf("DNP3 outstation %d on the serial port %s: %d points", set.Address, cfg.Serial.Port, len(cfg.Points))
	} else {
		logf("DNP3 outstation %d on %s port %d: %d points", set.Address, set.Transport, set.Port, len(cfg.Points))
	}
	return &dnp3Serving{Server: s, port: set.Port, transport: set.Transport}, vars, w, nil
}

func dnp3Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*dnp3Serving)
	set, cfg, vars, w, err := dnp3Config(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Port != cur.port {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
