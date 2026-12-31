// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// The servers the controller is (S7 server, BACnet server, DNP3 outstation, IEC 104 controlled station, CANopen node,
// EtherNet/IP adapter, PROFINET device): the gateway's server packages, which serve tags and write through a write
// path. Here a tag is a variable of the program: its id is the variable's path, its value the newest the runtime
// handed over, and a client's write goes into the program before the task's next run, where the node's list lets it.
//
// One server role is the same for every protocol: the list's rows to the protocol's points, the program's values to
// the server, a client's writes to the program. What differs is a protocol's adapter (a serverKind).

// srvRow is the part of a list row every server reads: the variable and whether a client may write it.
type srvRow struct {
	Variable *plc.Var `json:"variable"`
	Access   string   `json:"access"`
}

// tags are the variables a server serves, by their path (the tag id), and which of them clients may write.
type tags struct {
	env      plc.Env
	mu       sync.Mutex
	byID     map[string]plc.Var
	writable map[string]bool
	byV      map[int][]string
	// live is a value as the protocol takes it, where that is not liveOf's (by the tag id)
	live    func(id string, v any) any
	writes  uint64
	refused uint64
}

func newTags(env plc.Env) *tags {
	return &tags{env: env, byID: map[string]plc.Var{}, writable: map[string]bool{}, byV: map[int][]string{}}
}

// set takes the variables of a configuration.
func (t *tags) set(vars []plc.Var, writable map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byID, t.writable, t.byV = map[string]plc.Var{}, writable, map[int][]string{}
	for _, v := range vars {
		if _, dup := t.byID[v.Name]; dup {
			continue
		}
		t.byID[v.Name] = v
		t.byV[v.V] = append(t.byV[v.V], v.Name)
	}
}

// write is a client's write of a tag, into the program. A refusal's error says why.
func (t *tags) write(tagID string, v any, client string) error {
	t.mu.Lock()
	x, ok := t.byID[tagID]
	w := t.writable[tagID]
	t.mu.Unlock()
	switch {
	case !ok:
		t.count(&t.refused)
		return fmt.Errorf("no variable %s", tagID)
	case !w:
		t.count(&t.refused)
		return fmt.Errorf("%s is read only", tagID)
	}
	if err := t.env.Write(x.V, v); err != nil {
		t.count(&t.refused)
		return fmt.Errorf("%s: %w", tagID, err)
	}
	t.count(&t.writes)
	if client != "" {
		t.env.Logf("%s wrote %v to %s", client, v, tagID)
	}
	return nil
}

func (t *tags) count(c *uint64) {
	t.mu.Lock()
	*c++
	t.mu.Unlock()
}

// values are program values as the server's live values (a TIME: milliseconds).
func (t *tags) values(vals []plc.Value) []northbound.Value {
	now := time.Now().UnixMilli()
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []northbound.Value
	for _, v := range vals {
		for _, id := range t.byV[v.Var] {
			out = append(out, northbound.Value{ID: id, V: t.shown(id, v.Value), Q: 192, T: now})
		}
	}
	return out
}

// all are the newest values of every variable served (for a server just made).
func (t *tags) all() []northbound.Value {
	now := time.Now().UnixMilli()
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]string, 0, len(t.byID))
	for id := range t.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []northbound.Value
	for _, id := range ids {
		if v, ok := t.env.Value(t.byID[id].V); ok {
			out = append(out, northbound.Value{ID: id, V: t.shown(id, v), Q: 192, T: now})
		}
	}
	return out
}

func (t *tags) setLive(f func(id string, v any) any) {
	t.mu.Lock()
	t.live = f
	t.mu.Unlock()
}

func (t *tags) shown(id string, v any) any {
	if t.live != nil {
		return t.live(id, v)
	}
	return liveOf(v)
}

func liveOf(v any) any {
	if d, ok := v.(time.Duration); ok {
		return d.Milliseconds()
	}
	return v
}

// dataClass is the platform's kind of tag a variable is (bool, int, float, string): what a server's point carries.
func dataClass(t plc.Type) string {
	switch {
	case t == plc.BOOL:
		return "bool"
	case t.Float():
		return "float"
	case t == plc.STR:
		return "string"
	}
	return "int"
}

// wireName is the platform's wire type name of a variable's type (bool, int16, float32, string...).
func wireName(t plc.Type) string {
	return strings.ToLower(wireOf(t).String())
}

// ioDeviceState is the state of an I/O device's node (an MB_IO_DEVICE: a PROFINET device, an EtherNet/IP adapter):
// it runs; xConnected and uiClients its controllers; xRun whether one runs (in STOP or idle the outputs it gave last
// are held in the program); its error why the last connection was lost other than by the controller, until one is
// connected again.
func ioDeviceState(controllers int, run bool, lost string) plc.NodeState {
	return plc.NodeState{State: plc.StateRunning, Error: lost, Connected: plc.Bool(controllers > 0), Clients: plc.Int(controllers),
		Run: plc.Bool(controllers > 0 && run)}
}

// serving is a protocol's server while it runs.
type serving interface {
	SetValues([]northbound.Value)
	Stop()
	// view is the server's own status (clients, requests, the last error), for the IDE.
	view() any
}

// serverKind is a protocol's adapter: make (and start) its server for a node, or take a node's new configuration into
// the running one. reconfigure says ok=false when the server must be made again (its port changed).
type serverKind struct {
	// start makes and starts the server for the node; t is its write path.
	start func(ctx context.Context, n *plc.Node, t *tags, logf func(string, ...any)) (serving, []plc.Var, map[string]bool, error)
	// again takes a node's new configuration into the running server (false: start it again).
	again func(s serving, n *plc.Node, t *tags) (ok bool, vars []plc.Var, writable map[string]bool, err error)
	// files are what the IDE's actions make (an EDS, a GSDML), by action name.
	act func(s serving, n *plc.Node, action string) (string, []byte, error)
	// held are the values the protocol itself still holds for the program after a cold start (a BACnet client's
	// command in a priority array), by tag: written into the program again.
	held func(s serving) map[string]any
	// run tells the server whether the program runs, where its clients can ask for that.
	run func(s serving, run bool)
	// sendOnly: the protocol never writes into the program (a publisher), so its status leaves out the write counts.
	sendOnly bool
}

var serverKinds = map[string]serverKind{}

func registerServer(id string, k serverKind) {
	serverKinds[id] = k
	plc.Register(id, func(env plc.Env) plc.Role { return &srvRole{env: env, kind: k, tags: newTags(env), run: true} })
}

type srvRole struct {
	env  plc.Env
	kind serverKind
	tags *tags

	mu   sync.Mutex
	srv  serving
	node *plc.Node
	why  string
	run  bool
}

// Running: the program runs, or stops.
func (s *srvRole) Running(run bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run = run
	if s.srv != nil && s.kind.run != nil {
		s.kind.run(s.srv, run)
	}
}

func (s *srvRole) Apply(ctx context.Context, n *plc.Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.node = n
	if s.srv != nil && s.kind.again != nil {
		ok, vars, w, err := s.kind.again(s.srv, n, s.tags)
		if ok {
			if err == nil {
				s.tags.set(vars, w)
				s.srv.SetValues(s.tags.all())
			}
			s.why = errText(err)
			return err
		}
	}
	if s.srv != nil {
		s.srv.Stop()
		s.srv = nil
	}
	srv, vars, w, err := s.kind.start(ctx, n, s.tags, s.env.Logf)
	if err != nil {
		s.why = err.Error()
		return err
	}
	s.srv = srv
	if s.kind.run != nil {
		s.kind.run(srv, s.run)
	}
	s.tags.set(vars, w)
	srv.SetValues(s.tags.all())
	s.why = ""
	return nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *srvRole) Changed(vals []plc.Value) {
	s.mu.Lock()
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return
	}
	if out := s.tags.values(vals); len(out) > 0 {
		srv.SetValues(out)
	}
}

// Reset: the program's cold start. A value the protocol still holds for it (a command not relinquished) is written
// again, as a client role writes a device's inputs again.
func (s *srvRole) Reset() {
	s.mu.Lock()
	srv := s.srv
	s.mu.Unlock()
	if srv == nil || s.kind.held == nil {
		return
	}
	held := s.kind.held(srv)
	ids := make([]string, 0, len(held))
	for id := range held {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := s.tags.write(id, held[id], ""); err != nil {
			s.env.Logf("after the cold start, %s: %v", id, err)
		}
	}
}

func (s *srvRole) Status() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := map[string]any{"running": s.srv != nil}
	if s.srv != nil {
		var v map[string]any
		if b, err := json.Marshal(s.srv.view()); err == nil && json.Unmarshal(b, &v) == nil {
			for k, x := range v {
				if x != nil {
					st[k] = x
				}
			}
		}
	}
	s.tags.mu.Lock()
	st["variables"] = len(s.tags.byID)
	if !s.kind.sendOnly {
		st["writes"], st["writesRefused"] = s.tags.writes, s.tags.refused
	}
	s.tags.mu.Unlock()
	if s.why != "" {
		st["why"] = s.why
	}
	return st
}

func (s *srvRole) Act(ctx context.Context, action string) (string, error) {
	s.mu.Lock()
	srv, n := s.srv, s.node
	s.mu.Unlock()
	if s.kind.act == nil {
		return "", fmt.Errorf("no action %q", action)
	}
	if n == nil {
		return "", fmt.Errorf("not configured yet")
	}
	name, data, err := s.kind.act(srv, n, action)
	if err != nil {
		return "", err
	}
	if err := s.env.File(name, data); err != nil {
		return "", err
	}
	return name, nil
}

func (s *srvRole) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil {
		s.srv.Stop()
		s.srv = nil
	}
}

// rowsOf are a list's rows with a variable, each with its own fields (into r, a pointer to a struct the rows decode
// into) and the variable.
func rowsOf[R any](n *plc.Node, list string) ([]R, []srvRow, error) {
	var raw []json.RawMessage
	if err := n.Rows(list, &raw); err != nil {
		return nil, nil, err
	}
	var rs []R
	var base []srvRow
	for i, b := range raw {
		var x srvRow
		if err := json.Unmarshal(b, &x); err != nil {
			return nil, nil, fmt.Errorf("row %d: %w", i+1, err)
		}
		if x.Variable == nil {
			continue
		}
		var r R
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", x.Variable.Name, err)
		}
		rs = append(rs, r)
		base = append(base, x)
	}
	return rs, base, nil
}

// served is the variables of rows and which a client may write.
func served(base []srvRow) ([]plc.Var, map[string]bool) {
	vars := make([]plc.Var, 0, len(base))
	w := map[string]bool{}
	for _, r := range base {
		vars = append(vars, *r.Variable)
		if r.Access == "readwrite" || r.Access == "write" {
			w[r.Variable.Name] = true
		}
	}
	return vars, w
}
