// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec101server"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// The controller as an IEC 60870-5-101 controlled station (protocol iec101-slave) on a serial port: the program's
// variables as information objects (the same map as the IEC 104 server's) that the controlling station polls as class
// 1 and class 2 data (unbalanced) or receives as they change (balanced), and its commands into the variables the list
// lets be written.
func init() {
	registerServer("iec101-slave", serverKind{start: iec101Start, again: iec101Again})
}

type iec101Settings struct {
	lineSettings
	LinkTimeoutMs     int    `json:"linkTimeoutMs"`
	LinkRetries       *int   `json:"linkRetries"`
	FrameGapMs        int    `json:"frameGapMs"`
	LinkMode          string `json:"linkMode"`
	LinkAddress       int    `json:"linkAddress"`
	RemoteAddress     int    `json:"remoteAddress"`
	LinkAddressSize   int    `json:"linkAddressSize"`
	CauseSize         int    `json:"causeSize"`
	CommonAddressSize int    `json:"commonAddressSize"`
	ObjectAddressSize int    `json:"objectAddressSize"`
	TimeTags          string `json:"timeTags"`
	MeasuredClass2    bool   `json:"measuredClass2"`
	CyclicS           int    `json:"cyclicS"`
	QueueSize         int    `json:"queueSize"`
	Select            int    `json:"selectTimeout"`
	ShortPulseMs      int    `json:"shortPulseMs"`
	LongPulseMs       int    `json:"longPulseMs"`
	TimeZone          string `json:"timeZone"`
	Strict            bool   `json:"strict"`
}

// iec101Serving is the station on its line while it runs.
type iec101Serving struct {
	*iec101server.Server
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *iec101Serving) view() any { return s.Status() }
func (s *iec101Serving) Stop()     { s.cancel(); <-s.done }

// iec101Config: the IEC 101 defaults where the settings are blank: 9600 baud, 8 data bits, even parity, 1 stop bit
// (FT 1.2), unbalanced, link address 1 of 1 octet, cause 1 octet, common address 1 octet, object address 2 octets.
func iec101Config(n *plc.Node) (iec101Settings, iec101server.Config, []plc.Var, map[string]bool, error) {
	set := iec101Settings{lineSettings: lineSettings{BaudRate: 9600, DataBits: 8, Parity: "even", StopBits: 1}, LinkTimeoutMs: 1000,
		LinkMode: "unbalanced", LinkAddress: 1, LinkAddressSize: 1, CauseSize: 1, CommonAddressSize: 1, ObjectAddressSize: 2, TimeTags: "cp56",
		QueueSize: 1024, Select: 10, ShortPulseMs: 500, LongPulseMs: 2000, TimeZone: "utc"}
	three := 3
	set.LinkRetries = &three
	if err := n.SettingsInto(&set); err != nil {
		return set, iec101server.Config{}, nil, nil, err
	}
	port, err := serialPortOf(n)
	if err != nil {
		return set, iec101server.Config{}, nil, nil, err
	}
	if err := set.lineSettings.check(); err != nil {
		return set, iec101server.Config{}, nil, nil, err
	}
	rows, base, err := rowsOf[iec104Row](n, "points")
	if err != nil {
		return set, iec101server.Config{}, nil, nil, err
	}
	cfg := iec101server.Config{Version: 1, Line: iec60870server.SerialLine{Line: set.iecLine(port)},
		Timing:   iec60870.LinkTiming{LinkTimeoutMs: set.LinkTimeoutMs, LinkRetries: set.LinkRetries, FrameGapMs: set.FrameGapMs},
		LinkMode: set.LinkMode, LinkAddress: set.LinkAddress, RemoteAddress: set.RemoteAddress, LinkAddressSize: set.LinkAddressSize,
		CauseSize: set.CauseSize, CommonAddressSize: set.CommonAddressSize, ObjectAddressSize: set.ObjectAddressSize, TimeTags: set.TimeTags,
		MeasuredClass2: set.MeasuredClass2, CyclicS: set.CyclicS, QueueSize: set.QueueSize, SelectTimeout: set.Select,
		ShortPulseMs: set.ShortPulseMs, LongPulseMs: set.LongPulseMs, TimeZone: set.TimeZone, Strict: set.Strict}
	if cfg.Points, err = iecPoints(rows, base, "IEC 101"); err != nil {
		return set, cfg, nil, nil, err
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

func iec101Start(_ context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	_, cfg, vars, w, err := iec101Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := iec101server.New(iec104Core{t}, logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(ctx, 0) // a serial line: no port to listen on, so no error
	}()
	logf("IEC 101 station %d (%s) on the serial port %s: %d points", cfg.LinkAddress, cfg.LinkMode, cfg.Line.SerialPort, len(cfg.Points))
	return &iec101Serving{Server: s, cancel: cancel, done: done}, vars, w, nil
}

// iec101Again: the points and rules at once, the line opened again when its settings changed.
func iec101Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*iec101Serving)
	_, cfg, vars, w, err := iec101Config(n)
	if err != nil {
		return true, nil, nil, err
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
