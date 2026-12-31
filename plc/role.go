// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// Role is one protocol node of the project running: a server the PLC is (OPC UA server, EtherNet/IP adapter, PROFINET
// device...) or a client or controller it drives devices with (its devices are the node's Children).
type Role interface {
	// Apply takes the node's configuration: once after the role is made, and again whenever a download changed the
	// node or its devices (the variables' numbers may change with it). An error is the node's status; the role stays and
	// is given the same configuration again from time to time until it takes it (what runs already is left alone), or
	// the next one.
	Apply(ctx context.Context, n *Node) error
	// Changed: variables of the node that changed in the program, with their new values (all of them after a start or
	// a configuration). Called on the host's one goroutine: return quickly.
	Changed(vals []Value)
	// Status: what the IDE shows for the node (JSON).
	Status() any
	// Close ends the role: its connections closed, its ports free.
	Close()
}

// Switcher is a Role whose devices the program stops and starts through their IEC objects: xEnable FALSE stops a
// device (its connection closed, its object DISABLED), TRUE starts it again; a rising edge of xConfirmError starts a
// device with an error again (Switch off, then on). Switch is called on the host's goroutine, for a device of the
// role's node, also when the device is already so: return quickly. Such a role opens at Apply only the devices that
// are Enabled.
type Switcher interface {
	Switch(device string, on bool)
}

// Enabled is whether the program lets a node run (a device of the role's node): its IEC object's xEnable as the
// program last had it; TRUE while the program has given none, and for a node without the member.
func Enabled(e Env, n *Node) bool {
	v := n.member("XENABLE")
	if v == nil {
		return true
	}
	x, ok := e.Value(v.V)
	return !ok || x != false
}

// Resetter is a Role told of the program's cold starts: every variable is back at its initial value, and the values
// that come next are those, not the program's writes (a device's values to put into the program again).
type Resetter interface {
	Reset()
}

// Runner is a Role that follows the PLC program's RUN and STOP (a PROFINET controller's outputs: substitute values
// while the program stops). A role is in RUN until told otherwise: Running(false) comes before the first Apply of a
// role made while the program stops, and Running at each change.
type Runner interface {
	Running(run bool)
}

// Actor is a Role with actions the IDE asks for (a GSDML or EDS file to make, a device to find).
type Actor interface {
	Act(ctx context.Context, action string) (string, error)
}

// Value is a variable's value in the program (Decode's Go types). Echo: it is the value this program last wrote to the
// variable, coming back in the program's copy.
type Value struct {
	Var   int
	Value any
	Echo  bool
}

// Env is what the host gives a role.
type Env interface {
	// Write sets a variable of the program (before the next run of its task). The value is any of Encode's.
	Write(v int, value any) error
	// Value is a variable's newest value in the program (ok: one has come).
	Value(v int) (any, bool)
	// Var is the variable numbered v as the configuration names it.
	Var(v int) (Var, bool)
	Logf(format string, a ...any)
	// Dir is a folder of the node's own that stays across starts ("" when the runtime gave none).
	Dir() string
	// Home is the program's folder, shared by every node ("" when the runtime gave none).
	Home() string
	// File writes a file the IDE can read from the controller (MODULE_FILE fabric/<name>).
	File(name string, data []byte) error
}

// BatchEnv is an Env that takes several values as one (the host's; a test's may not): they go to the runtime in one
// Writes frame, so they reach the program before the same run of their task, never split over two (a trap's count and
// its variable bindings, one frame's inputs).
type BatchEnv interface {
	WriteAll(vals []Value) error
}

// WriteAll writes vals through env as one when it takes them so (BatchEnv), else one by one; it returns the first
// error and writes the rest.
func WriteAll(env Env, vals []Value) error {
	if b, ok := env.(BatchEnv); ok {
		return b.WriteAll(vals)
	}
	var first error
	for _, v := range vals {
		if err := env.Write(v.Var, v.Value); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// StateEnv is an Env that takes the states of the nodes' IEC objects (the host's; a test's may not).
type StateEnv interface {
	// State is the state of the role's node (node "") or of one of its devices (its id).
	State(node string, s NodeState)
}

// ReportState gives the host a node's state (node "": the role's own), when its env takes them. A role that reports
// states reports them from its Apply on; the host reports one for it otherwise (Running, or the error of Apply).
func ReportState(e Env, node string, s NodeState) {
	if se, ok := e.(StateEnv); ok {
		se.State(node, s)
	}
}

// Factory makes a role for a node of its protocol.
type Factory func(env Env) Role

var (
	regMu    sync.Mutex
	registry = map[string]Factory{}
)

// Register makes a protocol id of the IDE's packages (opcua-server, ethernetip-adapter...) run as the roles f makes.
// Registering an id twice panics: two packages may not claim one protocol.
func Register(protocol string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[protocol]; dup {
		panic(fmt.Sprintf("plc: protocol %q registered twice", protocol))
	}
	registry[protocol] = f
}

// Protocols are the registered protocol ids.
func Protocols() []string {
	regMu.Lock()
	defer regMu.Unlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func factory(protocol string) (Factory, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	f, ok := registry[protocol]
	return f, ok
}
