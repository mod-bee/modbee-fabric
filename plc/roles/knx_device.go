// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"fmt"
	"strings"

	"github.com/otfabric/go-knx/dpt"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/knxserver"
)

// The controller as a KNX IP device (protocol knx-device): a KNXnet/IP interface whose own device holds the program's
// variables as group objects. A group read is answered with the variable's value (R), a change is sent as a group
// write (T; a row may have a deadband and a minimum interval between its writes), a client's group write goes into the program where the row lets it (W), and so does another device's
// group response (U). KNX tools and visualisations tunnel to it (UDP, and TCP when set); with routing it is also a KNX
// IP router on the multicast group. It is the gateway's KNXnet/IP server (protocols/knxserver) with the list as its map.
func init() {
	registerServer("knx-device", serverKind{start: knxStart, again: knxAgain})
}

const (
	knxTunnelling = "tunnelling"
	knxRouting    = "routing"
)

type knxSettings struct {
	Name            string   `json:"name"`
	Address         string   `json:"address"`
	TunnelAddresses []string `json:"tunnelAddresses"`
	Mode            string   `json:"mode"`
	Port            int      `json:"port"`
	TCP             bool     `json:"tcp"`
	Discovery       bool     `json:"discovery"`
	MulticastGroup  string   `json:"multicastGroup"`
	Interface       string   `json:"interface"`
	Allow           []string `json:"allow"`
}

// knxRow is a group object: its group address and datapoint type, its flags (nil: the flag's default, on), and how
// often a change is sent (knxserver limits.go; blank: every change, at once).
type knxRow struct {
	GroupAddress  string  `json:"groupAddress"`
	DPT           string  `json:"dpt"`
	Read          *bool   `json:"read"`
	Write         bool    `json:"write"`
	Transmit      *bool   `json:"transmit"`
	Update        bool    `json:"update"`
	Deadband      float64 `json:"deadband"`
	MinIntervalMs int     `json:"minIntervalMs"`
}

type knxWriter struct{ t *tags }

func (w knxWriter) Write(_ context.Context, tagID string, v any, client string) error {
	return w.t.write(tagID, v, client)
}

type knxServing struct {
	*knxserver.Server
	port int
}

func (s *knxServing) view() any { return s.Status() }

// knxDPT is a datapoint type as the KNX driver names it (DPT_Value_Temp); its number (9.001) is taken too.
func knxDPT(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("no datapoint type (DPT_Switch, DPT_Value_Temp, 9.001 …)")
	}
	if s[0] < '0' || s[0] > '9' {
		return s, nil
	}
	t, err := dpt.Lookup(s)
	if err != nil || t.Name == "" {
		return "", fmt.Errorf("%s is not a KNX datapoint type with its subtype (1.001, 9.001 …)", s)
	}
	return t.Name, nil
}

func knxConfig(n *plc.Node) (knxSettings, knxserver.Config, []plc.Var, map[string]bool, error) {
	set := knxSettings{Address: "1.1.250", TunnelAddresses: []string{"1.1.251"}, Mode: knxTunnelling, Port: 3671, TCP: true, Discovery: true}
	if err := n.SettingsInto(&set); err != nil {
		return set, knxserver.Config{}, nil, nil, err
	}
	if set.Mode != knxTunnelling && set.Mode != knxRouting {
		return set, knxserver.Config{}, nil, nil, fmt.Errorf("%q is not a mode (tunnelling, routing)", set.Mode)
	}
	name := set.Name
	if name == "" {
		name = "ModBee PLC"
	}
	rows, base, err := rowsOf[knxRow](n, "objects")
	if err != nil {
		return set, knxserver.Config{}, nil, nil, err
	}
	cfg := knxserver.Config{Version: 1, Name: name, Address: set.Address, TunnelAddresses: set.TunnelAddresses, Allow: set.Allow,
		Discovery: set.Discovery, TCP: set.TCP, Routing: set.Mode == knxRouting, Interface: set.Interface, Security: "none"}
	if cfg.Routing {
		cfg.MulticastGroup = strings.TrimSpace(set.MulticastGroup)
	}
	vars := make([]plc.Var, 0, len(base))
	w := map[string]bool{}
	for i, r := range rows {
		v := base[i].Variable
		ga := strings.TrimSpace(r.GroupAddress)
		if ga == "" {
			return set, cfg, nil, nil, fmt.Errorf("%s: no group address", v.Name)
		}
		d, err := knxDPT(r.DPT)
		if err != nil {
			return set, cfg, nil, nil, fmt.Errorf("%s: %w", v.Name, err)
		}
		transmit := r.Transmit == nil || *r.Transmit
		cfg.Points = append(cfg.Points, knxserver.Point{TagID: v.Name, Path: v.Name, DataType: dataClass(v.Type),
			Address: ga + ":" + d, Writable: r.Write, Transmit: transmit, Read: r.Read, Update: r.Update, Deadband: r.Deadband,
			MinIntervalMs: r.MinIntervalMs})
		vars = append(vars, *v)
		if r.Write || r.Update {
			w[v.Name] = true
		}
	}
	return set, cfg, vars, w, nil
}

func knxStart(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error) {
	set, cfg, vars, w, err := knxConfig(n)
	if err != nil {
		return nil, nil, nil, err
	}
	s := knxserver.New(knxWriter{t}, logf)
	if err := s.SetConfig(cfg); err != nil {
		return nil, nil, nil, err
	}
	if err := s.Start(ctx, fmt.Sprintf(":%d", set.Port)); err != nil {
		s.Stop()
		return nil, nil, nil, fmt.Errorf("cannot serve KNXnet/IP on port %d: %w", set.Port, err)
	}
	logf("KNX IP device %s on port %d (%s): %d group objects", cfg.Address, set.Port, set.Mode, len(cfg.Points))
	return &knxServing{Server: s, port: set.Port}, vars, w, nil
}

func knxAgain(s serving, n *plc.Node, t *tags) (bool, []plc.Var, map[string]bool, error) {
	cur := s.(*knxServing)
	set, cfg, vars, w, err := knxConfig(n)
	if err != nil {
		return true, nil, nil, err
	}
	if set.Port != cur.port {
		return false, nil, nil, nil
	}
	// A changed setting makes the library server again inside SetConfig; a changed list is applied in place.
	cfg.Version = cur.Version() + 1
	if err := cur.SetConfig(cfg); err != nil {
		return true, nil, nil, err
	}
	return true, vars, w, nil
}
