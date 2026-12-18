// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"encoding/json"
	"fmt"
	"sort"
)

// Config is what the runtime sends: the project's nodes of the fabric (its part of the configuration, modules.fabric:
// the protocols and the devices under them, as the IDE lowers them for a module of a package).
type Config struct {
	Nodes []*Node `json:"nodes"`
}

// Node is a protocol or a device of the project: its settings and lists as the IDE's forms made them, each variable
// they name a Var.
type Node struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"` // the protocol's or device's id in its package
	Kind  string `json:"kind"` // protocol, device
	Iface string `json:"iface"`
	// IfaceKind: the kind of the interface (network, serial, can...), as the IDE's target describes it.
	IfaceKind string `json:"ifaceKind,omitempty"`
	// SerialPort: the device of the node's interface when it is a serial port of the runtime's ([serial] in
	// runtime.toml, the IDE's runtime settings, --serial): the runtime adds it (/dev/ttyUSB0).
	SerialPort string `json:"serialPort,omitempty"`
	Parent     string `json:"parent,omitempty"`
	Task       int    `json:"task"`
	// Settings: the node's settings (a setting that names a variable is a Var object).
	Settings json.RawMessage `json:"settings"`
	// Lists: each list's rows by list id (a field that names a variable is a Var object, null when the IDE found none).
	Lists map[string][]json.RawMessage `json:"lists"`
	// Object: the members of the node's IEC object (PLC1.Network.PN_Device: xRunning, eState, xConnected...) that the
	// program has, by member name; the host writes its state into them (object.go).
	Object map[string]*Var `json:"object,omitempty"`
	// Children: the devices under a protocol (filled from Parent).
	Children []*Node `json:"-"`
}

// Var is a variable of the program a node names: its path as declared, its type and its number on the wire.
type Var struct {
	V      int    `json:"v"`
	Name   string `json:"name"`
	Type   Type   `json:"type"`
	Length int    `json:"length,omitempty"` // a STRING's most characters
	Addr   uint32 `json:"addr"`
	Bit    *int   `json:"bit,omitempty"`
}

// ParseConfig reads the configuration and puts each device under its protocol.
func ParseConfig(b []byte) (*Config, error) {
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("the configuration: %w", err)
	}
	byID := map[string]*Node{}
	for _, n := range c.Nodes {
		byID[n.ID] = n
	}
	for _, n := range c.Nodes {
		if p := byID[n.Parent]; p != nil && n.Parent != n.ID {
			p.Children = append(p.Children, n)
		}
	}
	return &c, nil
}

// Roots are the nodes that are not under another node of the fabric: each runs as one Role with its devices.
func (c *Config) Roots() []*Node {
	byID := map[string]bool{}
	for _, n := range c.Nodes {
		byID[n.ID] = true
	}
	var out []*Node
	for _, n := range c.Nodes {
		if n.Parent == "" || !byID[n.Parent] {
			out = append(out, n)
		}
	}
	return out
}

// SettingsInto decodes the node's settings into s (a struct with json tags).
func (n *Node) SettingsInto(s any) error {
	if len(n.Settings) == 0 || string(n.Settings) == "null" {
		return nil
	}
	if err := json.Unmarshal(n.Settings, s); err != nil {
		return fmt.Errorf("%s: its settings: %w", n.Name, err)
	}
	return nil
}

// Rows decodes the rows of one list into out (a pointer to a slice of a struct with json tags; a variable field of
// type *Var).
func (n *Node) Rows(list string, out any) error {
	rows := n.Lists[list]
	if rows == nil {
		rows = []json.RawMessage{}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: list %s: %w", n.Name, list, err)
	}
	return nil
}

// Vars are the numbers of every variable the node and its devices name.
func (n *Node) Vars() []int {
	seen := map[int]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if num, ok := x["v"].(float64); ok {
				if _, named := x["name"].(string); named {
					seen[int(num)] = true
					return
				}
			}
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	var all func(n *Node)
	all = func(n *Node) {
		var s any
		_ = json.Unmarshal(n.Settings, &s)
		walk(s)
		for _, rows := range n.Lists {
			for _, r := range rows {
				var x any
				_ = json.Unmarshal(r, &x)
				walk(x)
			}
		}
		for _, c := range n.Children {
			all(c)
		}
	}
	all(n)
	out := make([]int, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// Same is whether two nodes (with their devices) are configured alike: a node that is the same after a download
// keeps running untouched.
func Same(a, b *Node) bool {
	ja, _ := json.Marshal(snapshot(a))
	jb, _ := json.Marshal(snapshot(b))
	return string(ja) == string(jb)
}

func snapshot(n *Node) any {
	kids := make([]any, 0, len(n.Children))
	for _, c := range n.Children {
		kids = append(kids, snapshot(c))
	}
	return map[string]any{"node": n, "children": kids}
}
