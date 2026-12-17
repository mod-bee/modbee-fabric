// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/canopenserver"
)

// The controller as a CANopen node (protocol canopen-node): a node on a CAN bus whose object dictionary holds the
// program's variables (manufacturer objects 0x2000-0x5FFF, profile objects up to 0x9FFF), read and written by a
// master's SDOs and mapped into PDOs; its EDS file made for the master's tool.
func init() {
	registerServer("canopen-node", serverKind{start: canopenStart, again: canopenAgain, act: canopenAct})
}

type canopenSettings struct {
	canlink.Link
	NodeID           int    `json:"nodeId"`
	LSS              bool   `json:"lss"`
	DeviceName       string `json:"deviceName"`
	VendorID         uint32 `json:"vendorId"`
	ProductCode      uint32 `json:"productCode"`
	Revision         uint32 `json:"revision"`
	SerialNumber     uint32 `json:"serialNumber"`
	DeviceType       uint32 `json:"deviceType"`
	HeartbeatMs      *int   `json:"heartbeatMs"`
	AutoStart        bool   `json:"autoStart"`
	Emergency        *bool  `json:"emergency"`
	TPDOType         *int   `json:"tpdoType"`
	TPDOInhibitMs    int    `json:"tpdoInhibitMs"`
	TPDOEventTimerMs int    `json:"tpdoEventTimerMs"`
}

type canopenRow struct {
	Index    string `json:"index"`
	SubIndex int    `json:"subIndex"`
	Type     string `json:"type"`
	PDO      string `json:"pdo"`
}

// canopenTypes: a variable's CANopen data type, unless the row names another.
var canopenTypes = map[plc.Type]string{
	plc.BOOL: "BOOLEAN", plc.SINT: "INTEGER8", plc.INT: "INTEGER16", plc.DINT: "INTEGER32", plc.LINT: "INTEGER64",
	plc.USINT: "UNSIGNED8", plc.BYTE: "UNSIGNED8", plc.UINT: "UNSIGNED16", plc.WORD: "UNSIGNED16", plc.UDINT: "UNSIGNED32",
	plc.DWORD: "UNSIGNED32", plc.ULINT: "UNSIGNED64", plc.LWORD: "UNSIGNED64", plc.REAL: "REAL32", plc.LREAL: "REAL64",
	plc.TIME: "INTEGER32", plc.STR: "VISIBLE_STRING",
}

type canopenWriter struct{ t *tags }

func (w canopenWriter) Write(_ context.Context, tagID string, v any, client string) (bool, error) {
	if strings.Contains(client, "PDO") {
		client = "" // a PDO's data: every change, not logged one by one
	}
	return false, w.t.write(tagID, v, client)
}

// canopenServing is the node and what keeps it on the bus: started again a second after its bus failed (an interface
// down, an adapter unplugged), as the gateway's.
type canopenServing struct {
	*canopenserver.Server
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	why    string
}

func (s *canopenServing) view() any {
	s.mu.Lock()
	why := s.why
	s.mu.Unlock()
	return struct {
		canopenserver.Status
		Why string `json:"busProblem,omitempty"`
	}{s.Status(), why}
}

func (s *canopenServing) Stop() {
	s.cancel()
	<-s.done
	s.Server.Stop()
}

func (s *canopenServing) keep(ctx context.Context, logf func(string, ...any)) {
	defer close(s.done)
	up := false
	for {
		if !up || !s.Up() {
			err := s.Start()
			s.mu.Lock()
			if err != nil {
				if s.why != err.Error() {
					logf("the CAN bus: %v (tried again every second)", err)
				}
				s.why = err.Error()
			} else {
				s.why = ""
			}
			s.mu.Unlock()
			up = err == nil
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func canopenConfig(n *plc.Node) (canopenserver.Config, []plc.Var, map[string]bool, error) {
	set := canopenSettings{Link: canlink.Link{Transport: "socketcan", Interface: "can0"}, NodeID: 10}
	if err := n.SettingsInto(&set); err != nil {
		return canopenserver.Config{}, nil, nil, err
	}
	hb, tpdo := 1000, 255
	if set.HeartbeatMs != nil {
		hb = *set.HeartbeatMs
	}
	if set.TPDOType != nil {
		tpdo = *set.TPDOType
	}
	emcy := set.Emergency == nil || *set.Emergency
	name := set.DeviceName
	if name == "" {
		name = "ModBee PLC"
	}
	cfg := canopenserver.Config{Version: 1, Link: set.Link, NodeID: set.NodeID, LSS: set.LSS, DeviceType: set.DeviceType, VendorID: set.VendorID,
		ProductCode: set.ProductCode, Revision: set.Revision, SerialNumber: set.SerialNumber, DeviceName: name, SoftwareVersion: "ModBee PLC", Maker: "ModBee PLC",
		HeartbeatMs: hb, AutoStart: set.AutoStart, Emergency: emcy, TPDOType: tpdo, TPDOInhibitMs: set.TPDOInhibitMs, TPDOEventTimerMs: set.TPDOEventTimerMs}
	rows, base, err := rowsOf[canopenRow](n, "objects")
	if err != nil {
		return cfg, nil, nil, err
	}
	for i, r := range rows {
		v := base[i].Variable
		idx, err := strconv.ParseInt(strings.TrimSpace(r.Index), 0, 32)
		if err != nil {
			return cfg, nil, nil, fmt.Errorf("%s: %q is not an index (0x2000)", v.Name, r.Index)
		}
		typ := r.Type
		if typ == "" || typ == "auto" {
			typ = canopenTypes[v.Type]
		}
		pdo := strings.ToUpper(strings.TrimSpace(r.PDO))
		cfg.Points = append(cfg.Points, canopenserver.Point{TagID: v.Name, Path: v.Name, DataType: dataClass(v.Type), Index: int(idx),
			SubIndex: r.SubIndex, Type: typ, Writable: base[i].Access == "readwrite", PDO: pdo})
	}
	vars, w := served(base)
	return cfg, vars, w, nil
}

func canopenStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	cfg, vars, w, err := canopenConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	store := ""
	if dir := t.env.Dir(); dir != "" {
		store = filepath.Join(dir, "canopen-node.store")
	}
	s := canopenserver.New(canopenWriter{t}, store, logf)
	s.OnEDS(func(b []byte) {
		if err := t.env.File("canopen-node.eds", b); err != nil {
			logf("the EDS file: %v", err)
		}
	})
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	kctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cs := &canopenServing{Server: s, cancel: cancel, done: make(chan struct{})}
	go cs.keep(kctx, logf)
	logf("CANopen node %d on %s: %d objects", cfg.NodeID, linkName(cfg.Link), len(cfg.Points))
	return cs, vars, w, nil
}

func linkName(l canlink.Link) string {
	switch l.Transport {
	case "serial":
		return l.SerialPort
	case "tcp":
		return fmt.Sprintf("%s:%d", l.Host, l.Port)
	}
	return l.Interface
}

func canopenAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*canopenServing)
	cfg, vars, w, err := canopenConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}

// canopenAct: "eds", the node's EDS file (fabric/canopen-node.eds), for the master's configuration tool.
func canopenAct(s serving, _ *plc.Node, action string) (string, []byte, error) {
	if action != "eds" {
		return "", nil, fmt.Errorf("no action %q", action)
	}
	if s == nil {
		return "", nil, fmt.Errorf("the node is not running, and its EDS file is made when it runs")
	}
	b := s.(*canopenServing).EDS()
	if len(b) == 0 {
		return "", nil, fmt.Errorf("no EDS yet")
	}
	return "canopen-node.eds", b, nil
}
