// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/iec61850server"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The controller as an IEC 61850 IED (protocol iec61850-server): an MMS server of one logical device made from the
// list, each row a data object of a common data class (SPS, MV, SPC...) a SCADA or gateway reads, gets in reports and,
// for a control or a setting, operates or writes into the program's variable. The model as served is the IED's CID
// file, for the client's configuration tool.
func init() {
	registerServer("iec61850-server", serverKind{start: iec61850Start, again: iec61850Again, act: iec61850Act})
}

type iec61850Settings struct {
	Port           int      `json:"port"`
	IEDName        string   `json:"iedName"`
	LDName         string   `json:"ldName"`
	Allow          []string `json:"allow"`
	MaxConnections int      `json:"maxConnections"`
	Password       string   `json:"password"`
	Reports        string   `json:"reports"`
	IntgPdMs       int      `json:"intgPdMs"`
	BufTimeMs      int      `json:"bufTimeMs"`
}

type iec61850Row struct {
	Object   string `json:"object"`
	CDC      string `json:"cdc"`
	CtlModel string `json:"ctlModel"`
	Comment  string `json:"comment"`
}

// iec61850Classes are the common data classes a row may be: what each takes (a STRING none) and whether a client
// writes it (a control is operated, a setting written).
var iec61850Classes = map[string]struct{ control, setting bool }{
	"SPS": {}, "DPS": {}, "INS": {}, "BCR": {}, "MV": {},
	"SPC": {control: true}, "DPC": {control: true}, "INC": {control: true}, "APC": {control: true},
	"SPG": {setting: true}, "ING": {setting: true}, "ASG": {setting: true},
}

// iec61850Core is the program as the server's core: a client's write or control goes into the variable; the status
// follows the program's own value after its task's run. The program keeps no history for the logs.
type iec61850Core struct{ t *tags }

func (c iec61850Core) Write(_ context.Context, tagID string, v any, client string) (northbound.Value, error) {
	return northbound.Value{}, c.t.write(tagID, v, client)
}

func (c iec61850Core) History(context.Context, []string, time.Time, int) ([]iec61850server.Sample, error) {
	return nil, nil
}

type iec61850Serving struct {
	*iec61850server.Server
	port int
	dir  string
}

func (s *iec61850Serving) view() any { return s.Status() }
func (s *iec61850Serving) Stop()     { s.Close() }

func iec61850Config(n *plc.Node) (iec61850Settings, iec61850server.Config, []plc.Var, map[string]bool, error) {
	set := iec61850Settings{Port: 102, IEDName: "PLC", LDName: "LD0", Reports: "both"}
	if err := n.SettingsInto(&set); err != nil {
		return set, iec61850server.Config{}, nil, nil, err
	}
	rows, base, err := rowsOf[iec61850Row](n, "points")
	if err != nil {
		return set, iec61850server.Config{}, nil, nil, err
	}
	cfg := iec61850server.Config{Version: 1, Source: "map", IEDName: set.IEDName, Product: "PLC",
		LDs:            []iec61850server.LD{{Inst: set.LDName}},
		MaxConnections: set.MaxConnections, AllowedClients: strings.Join(set.Allow, ","), Password: set.Password}
	var members []string
	for i, r := range rows {
		v := base[i].Variable
		class := dataClass(v.Type)
		if class == "string" {
			return set, cfg, nil, nil, fmt.Errorf("%s: a STRING has no IEC 61850 class here", v.Name)
		}
		ln, do, ok := strings.Cut(strings.TrimSpace(r.Object), ".")
		if !ok || ln == "" || do == "" || strings.Contains(do, ".") {
			return set, cfg, nil, nil, fmt.Errorf("%s: the data object %q is a logical node and a data object, as GGIO1.Ind1", v.Name, r.Object)
		}
		cdc := r.CDC
		if cdc == "" || cdc == "auto" {
			cdc = map[string]string{"bool": "SPS", "int": "INS", "float": "MV"}[class]
		}
		kind, known := iec61850Classes[cdc]
		if !known {
			return set, cfg, nil, nil, fmt.Errorf("%s: %q is not a common data class served here", v.Name, cdc)
		}
		ctl := ""
		if kind.control {
			ctl = r.CtlModel
			if ctl == "" {
				ctl = "direct-normal"
			}
		}
		write := kind.control || kind.setting
		base[i].Access = map[bool]string{true: "readwrite", false: "read"}[write]
		cfg.Points = append(cfg.Points, iec61850server.Point{TagID: v.Name, Path: v.Name, DataType: class, ReadOnly: !write,
			LD: set.LDName, LN: ln, DO: do, CDC: cdc, CtlModel: ctl, Desc: r.Comment})
		if !kind.setting {
			members = append(members, ln+"."+do)
		}
	}
	if set.Reports != "none" && len(members) > 0 {
		cfg.DataSets = []iec61850server.DataSet{{LD: set.LDName, Name: "Points", Members: members, Reports: set.Reports,
			IntgPdMs: set.IntgPdMs, BufTimeMs: set.BufTimeMs}}
	}
	vars, w := served(base)
	return set, cfg, vars, w, nil
}

func iec61850Start(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := iec61850Config(n)
	if err != nil {
		return nil, nil, nil, err
	}
	dir := ""
	if d := t.env.Dir(); d != "" {
		dir = filepath.Join(d, "iec61850-server")
	}
	s := iec61850server.New(iec61850Core{t}, dir, set.Port, plc.Version, logf)
	if err := s.SetConfig(ctx, cfg); err != nil {
		s.Close()
		return nil, nil, nil, err
	}
	logf("IEC 61850 server %s on port %d: %d data objects", set.IEDName, set.Port, len(cfg.Points))
	return &iec61850Serving{Server: s, port: set.Port, dir: dir}, vars, w, nil
}

func iec61850Again(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*iec61850Serving)
	set, cfg, vars, w, err := iec61850Config(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Port != cur.port {
		return false, nil, nil, nil
	}
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(context.Background(), cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}

// iec61850Act: "cid", the IED's model as it serves it now (fabric/iec61850-server.cid), for the client's tool.
func iec61850Act(s serving, _ *plc.Node, action string) (string, []byte, error) {
	if action != "cid" {
		return "", nil, fmt.Errorf("no action %q", action)
	}
	if s == nil {
		return "", nil, fmt.Errorf("the node is not running, and its CID file is made when it runs")
	}
	cur := s.(*iec61850Serving)
	if cur.dir == "" {
		return "", nil, fmt.Errorf("the runtime gave the node no folder to keep its CID file in")
	}
	b, err := os.ReadFile(filepath.Join(cur.dir, "gateway.cid"))
	if err != nil {
		return "", nil, fmt.Errorf("no CID file yet: %w", err)
	}
	return "iec61850-server.cid", b, nil
}
