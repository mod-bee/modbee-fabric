// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/s7server"
)

// The controller as an S7 server (protocol s7-server): the program's variables at S7 addresses (%DB1.DBW0, %M0.1,
// %Q0.0...) for HMIs, SCADA and other PLCs that speak S7comm (PUT/GET of an S7-1200/1500, WinCC, a LOGO!).
func init() {
	registerServer("s7-server", serverKind{start: s7Start, again: s7Again})
}

type s7Settings struct {
	Port        int      `json:"port"`
	Allow       []string `json:"allow"`
	PDUSize     int      `json:"pduSize"`
	MaxClients  int      `json:"maxClients"`
	IdleSeconds int      `json:"idleSeconds"`
}

type s7Row struct {
	Address string `json:"address"`
	S7Type  string `json:"s7Type"`
}

type s7Writer struct{ t *tags }

func (w s7Writer) Write(_ context.Context, tagID string, v any, _ string) (*northbound.Value, byte, error) {
	// (no client: the server writes the line of the log itself)
	if err := w.t.write(tagID, v, ""); err != nil {
		return nil, s7server.CodeAccess, err
	}
	return nil, s7server.CodeOK, nil
}

type s7Serving struct {
	*s7server.Server
	port int
}

func (s *s7Serving) view() any { return s.Status() }

func s7Config(n *plc.Node) (s7Settings, s7server.Config, []plc.Var, map[string]bool, error) {
	set := s7Settings{Port: 102, PDUSize: 480, MaxClients: 32}
	if err := n.SettingsInto(&set); err != nil {
		return set, s7server.Config{}, nil, nil, err
	}
	rows, base, err := rowsOf[s7Row](n, "points")
	if err != nil {
		return set, s7server.Config{}, nil, nil, err
	}
	cfg := s7server.Config{Version: 1, Allow: set.Allow, PDUSize: set.PDUSize, MaxClients: set.MaxClients, IdleSeconds: set.IdleSeconds}
	for i, r := range rows {
		v := base[i].Variable
		if wireOf(v.Type) == 0 {
			return set, cfg, nil, nil, fmt.Errorf("%s: a %s is not served over S7", v.Name, v.Type)
		}
		t := r.S7Type
		if t == "" || t == "auto" {
			t = ""
			if v.Type == plc.STR {
				t = "STRING"
			}
		}
		cfg.Points = append(cfg.Points, s7server.Point{TagID: v.Name, Address: r.Address, WireType: wireName(v.Type), S7Type: t,
			StringLength: v.Length, Writable: base[i].Access == "readwrite", Path: v.Name, DataType: string(v.Type)})
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

func s7Start(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := s7Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := s7server.New(s7Writer{t}, logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	if _, err := s.Start(ctx, fmt.Sprintf(":%d", set.Port)); err != nil {
		return nil, nil, nil, fmt.Errorf("cannot listen on port %d: %w", set.Port, err)
	}
	logf("S7 server on port %d: %d points", set.Port, len(cfg.Points))
	return &s7Serving{Server: s, port: set.Port}, vars, w, nil
}

func s7Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*s7Serving)
	set, cfg, vars, w, err := s7Config(n)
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
