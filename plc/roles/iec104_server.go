// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec104server"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// The controller as an IEC 60870-5-104 controlled station (protocol iec104-server): the program's variables as
// information objects (indications, measured values, counters) a SCADA master interrogates and receives
// spontaneously, and commands (single, double, set point...) into the variables the list lets be written.
func init() {
	registerServer("iec104-server", serverKind{start: iec104Start, again: iec104Again})
}

type iec104Settings struct {
	Port         int      `json:"port"`
	Allow        []string `json:"allow"`
	MaxSessions  int      `json:"maxSessions"`
	K            int      `json:"k"`
	W            int      `json:"w"`
	T1           int      `json:"t1"`
	T2           int      `json:"t2"`
	T3           int      `json:"t3"`
	EventQueue   int      `json:"eventQueue"`
	Select       int      `json:"selectTimeout"`
	ShortPulseMs int      `json:"shortPulseMs"`
	LongPulseMs  int      `json:"longPulseMs"`
	TimeZone     string   `json:"timeZone"`
}

type iec104Row struct {
	CommonAddress int     `json:"commonAddress"`
	IOA           int     `json:"ioa"`
	Type          string  `json:"type"`
	TimeTag       *bool   `json:"timeTag"`
	Group         int     `json:"group"`
	Deadband      float64 `json:"deadband"`
	CommandIOA    int     `json:"commandIoa"`
	Select        bool    `json:"select"`
}

type iec104Core struct{ t *tags }

func (c iec104Core) Write(_ context.Context, tagID string, v any, client string) (iec60870server.WriteResult, error) {
	if err := c.t.write(tagID, v, client); err != nil {
		return iec60870server.WriteResult{Error: err.Error()}, nil
	}
	return iec60870server.WriteResult{OK: true}, nil
}

type iec104Serving struct {
	*iec104server.Server
	port int
}

func (s *iec104Serving) view() any { return s.Status() }

func iec104Config(n *plc.Node) (iec104Settings, iec104server.Config, []plc.Var, map[string]bool, error) {
	set := iec104Settings{Port: 2404, K: 12, W: 8, T1: 15, T2: 10, T3: 20, EventQueue: 1024, Select: 10, ShortPulseMs: 500,
		LongPulseMs: 2000, TimeZone: "utc"}
	if err := n.SettingsInto(&set); err != nil {
		return set, iec104server.Config{}, nil, nil, err
	}
	rows, base, err := rowsOf[iec104Row](n, "points")
	if err != nil {
		return set, iec104server.Config{}, nil, nil, err
	}
	cfg := iec104server.Config{Version: 1, Allow: set.Allow, MaxSessions: set.MaxSessions,
		Link:       iec104server.Link{K: set.K, W: set.W, T1: set.T1, T2: set.T2, T3: set.T3},
		EventQueue: set.EventQueue, SelectTimeout: set.Select, ShortPulseMs: set.ShortPulseMs, LongPulseMs: set.LongPulseMs,
		TimeZone: set.TimeZone}
	if cfg.Points, err = iecPoints(rows, base, "IEC 104"); err != nil {
		return set, cfg, nil, nil, err
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

// iecPoints are the information objects of the rows of an IEC 104 or 101 controlled station (the same map: its ASDUs
// are the same; std names the standard in an error).
func iecPoints(rows []iec104Row, base []srvRow, std string) ([]iec60870server.Point, error) {
	var out []iec60870server.Point
	for i, r := range rows {
		v := base[i].Variable
		class := dataClass(v.Type)
		if class == "string" {
			return nil, fmt.Errorf("%s: a STRING has no %s form", v.Name, std)
		}
		typ := r.Type
		if typ == "" || typ == "auto" {
			typ = map[string]string{"bool": "single", "int": "scaled", "float": "float"}[class]
		}
		ca := r.CommonAddress
		if ca == 0 {
			ca = 1
		}
		timeTag := r.TimeTag == nil || *r.TimeTag
		out = append(out, iec60870server.Point{TagID: v.Name, Path: v.Name, DataType: class, CommonAddress: ca,
			IOA: r.IOA, Type: typ, TimeTag: timeTag, Group: r.Group, Deadband: r.Deadband, Writable: base[i].Access == "readwrite",
			CommandIOA: r.CommandIOA, Select: r.Select})
	}
	return out, nil
}

func iec104Start(_ context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := iec104Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := iec104server.New(iec104Core{t}, "", logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	if _, err := s.Start(fmt.Sprintf(":%d", set.Port)); err != nil {
		return nil, nil, nil, fmt.Errorf("cannot listen on port %d: %w", set.Port, err)
	}
	logf("IEC 104 server on port %d: %d points", set.Port, len(cfg.Points))
	return &iec104Serving{Server: s, port: set.Port}, vars, w, nil
}

func iec104Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*iec104Serving)
	set, cfg, vars, w, err := iec104Config(n)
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
