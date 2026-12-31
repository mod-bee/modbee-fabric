// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"fmt"
	"sort"
	"sync"
	"unicode/utf8"
)

// State is a node's state as its IEC object shows it (eState, the IDE's MB_NODE_STATE).
type State int

const (
	StateUnknown State = iota
	StateStopped
	StateRunning
	StateError
	StateDisabled
	StateNotConfigured
	StateConfigured
	StateNotFound
)

// NodeState is what a node's IEC object shows (the IDE's iec-objects library: MB_NODE and the types that extend
// it). A member the object's type does not have is left out.
type NodeState struct {
	State State
	// Error: the error it stopped on or works with now ("" none): xError while it is set; sLastError keeps the
	// last one after it is gone, and udiErrors counts each.
	Error string
	// Connected: xConnected (MB_DEVICE: it answers; MB_SERVER: a client is connected). nil: not known.
	Connected *bool
	// Clients: uiClients (MB_SERVER), the clients connected. nil: not known.
	Clients *int
	// Run: xRun (MB_IO_DEVICE), whether the controller that owns its outputs runs (PROFINET: the provider state of
	// its frames; EtherNet/IP: the run/idle header). FALSE: the outputs it gave last are held. nil: not known.
	Run *bool
}

// Bool and Int give the pointers of NodeState.
func Bool(b bool) *bool { return &b }
func Int(n int) *int    { return &n }

// objects writes the nodes' states into their IEC objects: only the members that changed, and every member again
// after a cold start (the object is back at its initial values) or a configuration (the members may be other
// variables).
type objects struct {
	mu    sync.Mutex
	h     *Host
	nodes map[string]*object
}

type object struct {
	task    int
	members map[string]*Var // by member name, upper case
	state   NodeState
	set     bool // a state was reported
	byRole  bool // by the role (not the host's own after Apply)
	last    string
	errors  uint32
	wrote   map[string]string // each member's value last written, as text
}

// configure takes the nodes' objects: those kept keep their states (written again), the others go.
func (o *objects) configure(nodes []*Node) {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := map[string]*object{}
	for _, n := range nodes {
		if len(n.Object) == 0 {
			continue
		}
		ob := o.nodes[n.ID]
		if ob == nil {
			ob = &object{}
		}
		ob.task, ob.members, ob.wrote = n.Task, map[string]*Var{}, map[string]string{}
		for k, v := range n.Object {
			if v != nil {
				ob.members[upper(k)] = v
			}
		}
		next[n.ID] = ob
	}
	o.nodes = next
	for _, id := range o.ids() {
		o.write(o.nodes[id])
	}
}

// report is a node's new state, from its role or (byRole false) the host.
func (o *objects) report(node string, s NodeState, byRole bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ob := o.nodes[node]
	if ob == nil {
		return
	}
	if s.Error != "" && s.Error != ob.state.Error {
		ob.errors++
		ob.last = s.Error
	}
	ob.state, ob.set = s, true
	ob.byRole = ob.byRole || byRole
	o.write(ob)
}

// newRole: the node has a new role, which may not report its state.
func (o *objects) newRole(node string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if ob := o.nodes[node]; ob != nil {
		ob.byRole = false
	}
}

// failed is whether the node has an error now.
func (o *objects) failed(node string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	ob := o.nodes[node]
	return ob != nil && ob.state.Error != ""
}

// failedWith is whether the node still shows this error (its role has reported nothing since).
func (o *objects) failedWith(node, why string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	ob := o.nodes[node]
	return ob != nil && ob.state.Error == why
}

// byRole is whether the node's role reports its state itself.
func (o *objects) byRole(node string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	ob := o.nodes[node]
	return ob != nil && ob.byRole
}

// reset: the program's cold start on a task: its objects are written again.
func (o *objects) reset(task int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, id := range o.ids() {
		if ob := o.nodes[id]; ob.task == task {
			ob.wrote = map[string]string{}
			o.write(ob)
		}
	}
}

func (o *objects) ids() []string {
	ids := make([]string, 0, len(o.nodes))
	for id := range o.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// write sends the members that changed; o.mu held. Nothing is written before a state is reported: the object keeps
// its initial values (a disabled node's DISABLED) until then.
func (o *objects) write(ob *object) {
	if !ob.set {
		return
	}
	s := ob.state
	vals := map[string]any{
		"XRUNNING":   s.State == StateRunning,
		"XERROR":     s.Error != "",
		"ESTATE":     int(s.State),
		"SLASTERROR": ob.last,
		"UDIERRORS":  ob.errors,
	}
	if s.Connected != nil {
		vals["XCONNECTED"] = *s.Connected
	}
	if s.Clients != nil {
		vals["UICLIENTS"] = *s.Clients
	}
	if s.Run != nil {
		vals["XRUN"] = *s.Run
	}
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := ob.members[k]
		if v == nil {
			continue
		}
		x := vals[k]
		if str, ok := x.(string); ok && v.Type == STR {
			x = clip(str, v.Length)
		}
		text := fmt.Sprint(x)
		if w, ok := ob.wrote[k]; ok && w == text {
			continue
		}
		if err := o.h.write(v.V, x); err != nil {
			o.h.Logf("%s: %v", v.Name, err)
			continue
		}
		ob.wrote[k] = text
	}
}

// clip shortens a text to n bytes (0: no limit), not inside a character.
func clip(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

// member is the variable of a member of the node's object (its name in upper case), nil when it has none.
func (n *Node) member(name string) *Var {
	for k, v := range n.Object {
		if upper(k) == name {
			return v
		}
	}
	return nil
}
