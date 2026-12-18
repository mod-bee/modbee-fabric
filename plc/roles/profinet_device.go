// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/profinetserver"
)

// The controller as a PROFINET IO device (protocol profinet-device): a station a PROFINET controller (an S7-1500, a
// Codesys PLC) finds by its name (DCP) and connects to; each slot a module of the program's variables, its inputs
// sent to the controller every cycle and its outputs written into the program. The GSDML file the controller's
// engineering tool takes is made from the list. Raw Ethernet: the fabric program needs CAP_NET_RAW.
func init() {
	registerServer("profinet-device", serverKind{start: pnStart, again: pnAgain, act: pnAct,
		held: func(s serving) map[string]any { return s.(*pnServing).Held() }})
}

type pnSettings struct {
	Interface   string `json:"interface"`
	StationName string `json:"stationName"`
	VendorID    *int   `json:"vendorId"`
	DeviceID    *int   `json:"deviceId"`
}

type pnRow struct {
	Slot      uint16 `json:"slot"`
	Subslot   uint16 `json:"subslot"`
	Direction string `json:"direction"`
	PNType    string `json:"pnType"`
}

// pnTypes: a variable's PROFINET data type, unless the row names another.
var pnTypes = map[plc.Type]string{
	plc.BOOL: "Boolean", plc.SINT: "Integer8", plc.USINT: "Unsigned8", plc.BYTE: "Unsigned8", plc.INT: "Integer16", plc.UINT: "Unsigned16",
	plc.WORD: "Unsigned16", plc.DINT: "Integer32", plc.UDINT: "Unsigned32", plc.DWORD: "Unsigned32", plc.LINT: "Integer64",
	plc.ULINT: "Unsigned64", plc.LWORD: "Unsigned64", plc.REAL: "Float32", plc.LREAL: "Float64", plc.TIME: "Integer32",
}

type pnWriter struct{ t *tags }

func (w pnWriter) Write(_ context.Context, tagID string, v any, client string) error {
	return w.t.write(tagID, v, "") // the controller's outputs: every cycle's change, not logged one by one
}

type pnServing struct {
	*profinetserver.Server
	port   profinetserver.Port
	iface  string
	gsdml  string
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *pnServing) view() any { return s.Status() }

func (s *pnServing) Stop() {
	s.cancel()
	<-s.done
	s.port.Close()
}

func pnConfig(n *plc.Node) (pnSettings, profinetserver.Config, []plc.Var, map[string]bool, error) {
	set := pnSettings{Interface: "eth0", StationName: "modbee-plc"}
	if err := n.SettingsInto(&set); err != nil {
		return set, profinetserver.Config{}, nil, nil, err
	}
	vendor, device := 0xF000, 1
	if set.VendorID != nil {
		vendor = *set.VendorID
	}
	if set.DeviceID != nil {
		device = *set.DeviceID
	}
	cfg := profinetserver.Config{Version: 1, StationName: set.StationName, VendorID: uint16(vendor), DeviceID: uint16(device),
		Product: &profinetserver.Product{Name: "ModBee PLC", Family: "PLCs", OrderID: "MODBEE-PLC", MainFamily: "PLCs"}}
	rows, base, err := rowsOf[pnRow](n, "points")
	if err != nil {
		return set, cfg, nil, nil, err
	}
	for i, r := range rows {
		v := base[i].Variable
		typ := r.PNType
		if typ == "" || typ == "auto" {
			t, ok := pnTypes[v.Type]
			if !ok {
				return set, cfg, nil, nil, fmt.Errorf("%s: a %s is not carried by PROFINET IO", v.Name, v.Type)
			}
			typ = t
		}
		dir := r.Direction
		if dir == "" {
			dir = "input"
		}
		sub := r.Subslot
		if sub == 0 {
			sub = 1
		}
		// what the controller writes (an output of its own) goes into the program
		base[i].Access = map[bool]string{true: "readwrite", false: "read"}[dir == "output"]
		cfg.Points = append(cfg.Points, profinetserver.Point{TagID: v.Name, Path: v.Name, DataType: dataClass(v.Type), Slot: r.Slot,
			Subslot: sub, Direction: dir, PNType: typ})
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

func pnStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := pnConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	port, err := profinetserver.OpenInterface(set.Interface)
	if err != nil {
		return nil, nil, nil, err
	}
	path := ""
	if dir := t.env.Dir(); dir != "" {
		path = filepath.Join(dir, "gsdml.xml")
	}
	s := profinetserver.New(pnWriter{t}, port, path, plc.Version, logf)
	if err := s.SetConfig(cfg); err != nil {
		port.Close()
		return nil, nil, nil, err
	}
	// the controller in the node's object: connected, RUN or STOP (its outputs held then), why it was lost
	s.OnController(func(c profinetserver.ControllerState) {
		plc.ReportState(t.env, "", ioDeviceState(c.Controllers, c.Run, c.Lost))
	})
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ps := &pnServing{Server: s, port: port, iface: set.Interface, gsdml: path, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(ps.done)
		s.Run(rctx)
	}()
	logf("PROFINET device %s on %s: %d submodules", set.StationName, set.Interface, len(cfg.Points))
	return ps, vars, w, nil
}

func pnAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*pnServing)
	set, cfg, vars, w, err := pnConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Interface != cur.iface {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}

// pnAct: "gsdml", the device's GSDML file under its own name (GSDML-V2.x-ModBee-...xml), for the controller's
// engineering tool.
func pnAct(s serving, _ *plc.Node, action string) (string, []byte, error) {
	if action != "gsdml" {
		return "", nil, fmt.Errorf("no action %q", action)
	}
	if s == nil {
		return "", nil, fmt.Errorf("the device is not running, and its GSDML file is made when it runs")
	}
	ps := s.(*pnServing)
	if ps.gsdml == "" {
		return "", nil, fmt.Errorf("the device has no folder for its GSDML file")
	}
	b, err := os.ReadFile(ps.gsdml)
	if err != nil {
		return "", nil, err
	}
	return "profinet-device.xml", b, nil
}
