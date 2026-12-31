// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-ads/adscodec"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/adsserver"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The controller as a Beckhoff controller (protocol ads-server): the program's variables as those of a TwinCAT PLC, for
// Beckhoff controllers, TwinCAT and every other ADS client. Only the clients of the node's list are let in; a variable is
// written where its row lets it; nobody starts or stops the program this way.
func init() {
	registerServer("ads-server", serverKind{start: adsStart, again: adsAgain,
		run: func(s serving, run bool) { s.(*adsServing).SetState(run) }})
}

type adsSettings struct {
	Port       int    `json:"port"`
	NetID      string `json:"netId"`
	AMSPort    int    `json:"amsPort"`
	MaxClients int    `json:"maxClients"`
}

type adsPoint struct {
	// Name is the variable as clients see it; blank: the program's own name.
	Name string `json:"name"`
	// ADSType is LTIME for a TIME shown as 64 bits; else the variable's own type.
	ADSType string `json:"adsType"`
}

type adsWriter struct {
	t    *tags
	long map[string]bool
}

func (w adsWriter) Write(_ context.Context, tagID string, v any, _ string) (*northbound.Value, adscodec.ReturnCode, error) {
	// (a number for a TIME is milliseconds in the program's write path: an LTIME comes in nanoseconds)
	if w.long[tagID] {
		ns, ok := v.(int64)
		if !ok {
			return nil, adscodec.CodeInvalidData, fmt.Errorf("%s: %v is no LTIME", tagID, v)
		}
		v = time.Duration(ns)
	}
	// (no client: the server writes the line of the log itself)
	if err := w.t.write(tagID, v, ""); err != nil {
		return nil, adscodec.CodeInvalidData, err
	}
	return nil, adscodec.CodeOK, nil
}

type adsServing struct {
	*adsserver.Server
	port int
	// long is the writer's: the variables shown as LTIME, changed with the configuration
	long map[string]bool
}

func (s *adsServing) view() any { return s.Status() }

// adsName is a variable's name for clients: TwinCAT's have the program or the list before them, a global variable here
// may stand alone.
func adsName(row, path string) string {
	if n := strings.TrimSpace(row); n != "" {
		return n
	}
	if !strings.Contains(path, ".") {
		return "GVL." + path
	}
	return path
}

func adsConfig(n *plc.Node) (adsSettings, adsserver.Config, []plc.Var, map[string]bool, map[string]bool, error) {
	set := adsSettings{Port: 48898, AMSPort: adsserver.DefaultAMSPort, MaxClients: 32}
	fail := func(err error) (adsSettings, adsserver.Config, []plc.Var, map[string]bool, map[string]bool, error) {
		return set, adsserver.Config{}, nil, nil, nil, err
	}
	if err := n.SettingsInto(&set); err != nil {
		return fail(err)
	}
	rows, base, err := rowsOf[adsPoint](n, "points")
	if err != nil {
		return fail(err)
	}
	cfg := adsserver.Config{Version: 1, NetID: strings.TrimSpace(set.NetID), AMSPort: set.AMSPort, Name: n.Name, MaxClients: set.MaxClients}
	if err := n.Rows("clients", &cfg.Clients); err != nil {
		return fail(err)
	}
	long := map[string]bool{}
	for i, r := range rows {
		v := base[i].Variable
		p := adsserver.Point{TagID: v.Name, Name: adsName(r.Name, v.Name), Type: string(v.Type), Writable: base[i].Access == "readwrite", Path: v.Name}
		switch {
		case v.Type == plc.STR:
			p.StringLength = v.Length
		case v.Type == plc.TIME && r.ADSType == "LTIME":
			p.Type, long[v.Name] = "LTIME", true
		case r.ADSType == "LTIME":
			return fail(fmt.Errorf("%s is a %s: only a TIME is shown as LTIME", v.Name, v.Type))
		}
		cfg.Points = append(cfg.Points, p)
	}
	vars, w := served(base)
	return set, cfg, vars, w, long, nil
}

// adsLive: a TIME is given in milliseconds, one shown as LTIME in nanoseconds.
func adsLive(long map[string]bool) func(string, any) any {
	return func(id string, v any) any {
		if d, ok := v.(time.Duration); ok && long[id] {
			return d.Nanoseconds()
		}
		return liveOf(v)
	}
}

func adsStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, long, err := adsConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := adsserver.New(adsWriter{t, long}, logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	if _, err := s.Start(ctx, fmt.Sprintf(":%d", set.Port)); err != nil {
		return nil, nil, nil, err
	}
	t.setLive(adsLive(long))
	if len(cfg.Clients) == 0 {
		logf("ADS server on port %d: its list of clients is empty, so nobody is let in", set.Port)
	} else {
		logf("ADS server on port %d: %d variables, %d clients", set.Port, len(cfg.Points), len(cfg.Clients))
	}
	return &adsServing{Server: s, port: set.Port, long: long}, vars, w, nil
}

// adsAgain takes a new configuration into the running server. One that shows other variables as LTIME starts it again: a
// write on its way would be taken in the wrong unit.
func adsAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*adsServing)
	set, cfg, vars, w, long, err := adsConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	same := set.Port == cur.port && len(long) == len(cur.long)
	for id := range long {
		same = same && cur.long[id]
	}
	if !same {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
