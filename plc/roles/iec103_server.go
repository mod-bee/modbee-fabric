// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec103server"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// The controller as IEC 60870-5-103 protection equipment (protocol iec103-slave) on a serial port, for a control
// system or substation RTU that reads its bays' equipment over IEC 103: the program's variables as indications (ASDU 1,
// on change and to a general interrogation), measurands (sets of ASDU 3 or 9, cyclically as class 2 data), generic data
// entries and channels of the disturbance records; a general command switches an indication the list lets be written,
// a generic write sets a writable entry.
func init() {
	registerServer("iec103-slave", serverKind{start: iec103Start, again: iec103Again})
}

type iec103Settings struct {
	lineSettings
	LinkTimeoutMs       int      `json:"linkTimeoutMs"`
	LinkRetries         *int     `json:"linkRetries"`
	FrameGapMs          int      `json:"frameGapMs"`
	LinkAddress         int      `json:"linkAddress"`
	CommonAddress       int      `json:"commonAddress"`
	FunctionType        int      `json:"functionType"`
	Compatibility       int      `json:"compatibility"`
	Manufacturer        string   `json:"manufacturer"`
	Software            string   `json:"software"`
	MeasurandMs         int      `json:"measurandMs"`
	SyncTimeoutH        int      `json:"syncTimeoutH"`
	AnswerBroadcastSync bool     `json:"answerBroadcastSync"`
	TimeZone            string   `json:"timeZone"`
	Trigger             *plc.Var `json:"disturbanceTrigger"`
	IntervalMs          int      `json:"disturbanceIntervalMs"`
	Before              int      `json:"disturbanceBefore"`
	After               int      `json:"disturbanceAfter"`
}

type iec103Row struct {
	Kind     string  `json:"kind"`
	Fun      *int    `json:"fun"`
	Inf      int     `json:"inf"`
	Position int     `json:"position"`
	Scale    float64 `json:"scale"`
	Group    int     `json:"group"`
	Entry    int     `json:"entry"`
	Channel  int     `json:"channel"`
}

// iec103Serving is the equipment on its line while it runs.
type iec103Serving struct {
	*iec103server.Server
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *iec103Serving) view() any { return s.Status() }
func (s *iec103Serving) Stop()     { s.cancel(); <-s.done }

// iec103Config: the defaults where the settings are blank are IEC 103's line (9600 baud, 8 data bits, even parity, 1
// stop bit), link address 1 and its common address, function type 160 (overcurrent protection), compatibility level 3.
func iec103Config(n *plc.Node) (iec103Settings, iec103server.Config, []plc.Var, map[string]bool, error) {
	three := 3
	set := iec103Settings{lineSettings: lineSettings{BaudRate: 9600, DataBits: 8, Parity: "even", StopBits: 1}, LinkTimeoutMs: 1000,
		LinkRetries: &three, LinkAddress: 1, FunctionType: 160, Compatibility: 3, Manufacturer: "MODBEE", MeasurandMs: 1000,
		SyncTimeoutH: 23, TimeZone: "utc", IntervalMs: 20, Before: 50, After: 200}
	if err := n.SettingsInto(&set); err != nil {
		return set, iec103server.Config{}, nil, nil, err
	}
	port, err := serialPortOf(n)
	if err != nil {
		return set, iec103server.Config{}, nil, nil, err
	}
	if err := set.lineSettings.check(); err != nil {
		return set, iec103server.Config{}, nil, nil, err
	}
	rows, base, err := rowsOf[iec103Row](n, "points")
	if err != nil {
		return set, iec103server.Config{}, nil, nil, err
	}
	cfg := iec103server.Config{Version: 1, Line: iec60870server.SerialLine{Line: set.iecLine(port)},
		Timing:      iec60870.LinkTiming{LinkTimeoutMs: set.LinkTimeoutMs, LinkRetries: set.LinkRetries, FrameGapMs: set.FrameGapMs},
		LinkAddress: set.LinkAddress, CommonAddress: set.CommonAddress, FunctionType: set.FunctionType, Compatibility: set.Compatibility,
		Manufacturer: set.Manufacturer, Software: set.Software, MeasurandMs: set.MeasurandMs, SyncTimeoutH: set.SyncTimeoutH,
		AnswerBroadcastSync: set.AnswerBroadcastSync, TimeZone: set.TimeZone}
	for i, r := range rows {
		v := base[i].Variable
		class := dataClass(v.Type)
		kind := r.Kind
		if kind == "" || kind == "auto" {
			kind = map[string]string{"bool": iec103server.KindIndication, "int": iec103server.KindMeasurand, "float": iec103server.KindMeasurand,
				"string": iec103server.KindGeneric}[class]
		}
		fun := set.FunctionType
		if r.Fun != nil {
			fun = *r.Fun
		}
		pos := r.Position
		if pos == 0 && kind == iec103server.KindMeasurand {
			pos = 1
		}
		cfg.Points = append(cfg.Points, iec103server.Point{TagID: v.Name, Path: v.Name, DataType: class, Kind: kind, Fun: fun, Inf: r.Inf,
			Position: pos, Scale: r.Scale, Group: r.Group, Entry: r.Entry, Channel: r.Channel, Writable: base[i].Access == "readwrite"})
	}
	vars, w := served(base)
	if t := set.Trigger; t != nil && t.Name != "" {
		if c := dataClass(t.Type); c != "bool" && c != "int" {
			return set, cfg, nil, nil, fmt.Errorf("the disturbance trigger %s is a %s: a BOOL or an integer starts a record", t.Name, t.Type)
		}
		// the trigger is served (its changes reach the recorder) without being a point of the map
		vars = append(vars, *t)
		cfg.Disturbances = iec103server.Disturbances{Enabled: true, Trigger: t.Name, IntervalMs: set.IntervalMs, Before: set.Before, After: set.After}
	}
	return set, cfg, vars, w, nil
}

func iec103Start(_ context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	_, cfg, vars, w, err := iec103Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := iec103server.New(iec104Core{t}, logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(ctx, 0) // a serial line: no port to listen on, so no error
	}()
	logf("IEC 103 equipment %d (function type %d) on the serial port %s: %d points", cfg.LinkAddress, cfg.FunctionType, cfg.Line.SerialPort, len(cfg.Points))
	return &iec103Serving{Server: s, cancel: cancel, done: done}, vars, w, nil
}

// iec103Again: the map and recorder at once, the line opened again when its settings changed.
func iec103Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*iec103Serving)
	_, cfg, vars, w, err := iec103Config(n)
	if err != nil {
		return true, nil, nil, err
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
