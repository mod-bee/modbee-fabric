// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// StatusEvery is how often the host reports its status (the runtime takes a silence of 15 s for a hang).
const StatusEvery = time.Second

// A role whose Apply failed is given its configuration again after retryFirst, then after twice as long each time, up
// to retryMost (an interface that came up later, a port that another program held, a serial adapter plugged in).
var retryFirst, retryMost = 5 * time.Second, time.Minute

// Host runs the roles of the runtime's configuration over its connection (fd 3).
type Host struct {
	Version string
	Dir     string // the runtime's folder for the program ("" for none)

	conn io.ReadWriter
	wmu  sync.Mutex // the connection's writes

	mu      sync.Mutex // what follows, between the host's goroutine and the roles' writes
	vars    map[int]Var
	values  map[int]any
	written map[int][]byte // what this program last wrote to each variable (for Value.Echo)
	seen    map[int][]byte // each variable's bytes as the program's copy last had them (a copy sent again is no change)
	pending []Raw
	kick    chan struct{}

	nodes map[string]*running // by node id: the host's goroutine only
	objs  *objects
	ctx   context.Context // Run's
	stop  bool            // the PLC program is not in RUN (KindState): the host's goroutine only
}

type running struct {
	node     *Node
	env      *env
	role     Role
	vars     map[int]bool
	err      string
	disabled bool          // the program stopped it (its object's xEnable FALSE)
	wait     time.Duration // between the last try and the next; 0: none
	next     time.Time
	ctx      context.Context
	stop     context.CancelFunc
}

// NewHost makes a host on the runtime's connection.
func NewHost(conn io.ReadWriter, version, dir string) *Host {
	h := &Host{Version: version, Dir: dir, conn: conn, vars: map[int]Var{}, values: map[int]any{}, written: map[int][]byte{}, seen: map[int][]byte{},
		kick: make(chan struct{}, 1), nodes: map[string]*running{}}
	h.objs = &objects{h: h, nodes: map[string]*object{}}
	return h
}

type event struct {
	kind    byte
	payload []byte
	err     error
}

// Run serves the runtime until its connection ends (the runtime ended or stopped the program) or ctx is done; every
// role is closed then.
func (h *Host) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h.ctx = ctx
	hello, _ := json.Marshal(map[string]any{"version": h.Version, "protocols": Protocols()})
	if err := h.send(KindHello, hello); err != nil {
		return err
	}
	events := make(chan event, 64)
	go func() {
		for {
			k, p, err := ReadFrame(h.conn)
			select {
			case events <- event{k, p, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	go h.writer(ctx)
	tick := time.NewTicker(StatusEvery)
	defer tick.Stop()
	defer h.closeAll()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			h.again(time.Now())
			h.sendStatus()
		case e := <-events:
			if e.err != nil {
				if errors.Is(e.err, io.EOF) || errors.Is(e.err, io.ErrUnexpectedEOF) {
					return nil // the runtime closed its end
				}
				return e.err
			}
			switch e.kind {
			case KindConfig:
				h.configure(ctx, e.payload)
				h.sendStatus()
			case KindValues:
				h.took(e.payload)
			case KindAction:
				h.action(ctx, e.payload)
			case KindReset:
				if len(e.payload) == 1 {
					h.reset(int(e.payload[0]))
				}
			case KindState:
				if len(e.payload) == 1 {
					h.running(e.payload[0] != 0)
				}
			}
		}
	}
}

// reset: the program's cold start, told with the first copy of a task after it. What this program wrote is no longer
// in the variables; each role of a node on the task that keeps values in them is told.
func (h *Host) reset(task int) {
	h.mu.Lock()
	ids := make([]string, 0, len(h.nodes))
	for id, r := range h.nodes {
		if r.node.Task != task {
			continue
		}
		ids = append(ids, id)
		for v := range r.vars {
			delete(h.written, v)
			delete(h.seen, v)
		}
	}
	sort.Strings(ids)
	var rs []Resetter
	for _, id := range ids {
		if r, ok := h.nodes[id].role.(Resetter); ok {
			rs = append(rs, r)
		}
	}
	h.mu.Unlock()
	h.objs.reset(task)
	for _, r := range rs {
		r.Reset()
	}
}

// running: the PLC program went to RUN (true) or out of it; every role that follows it is told.
func (h *Host) running(run bool) {
	h.stop = !run
	ids := make([]string, 0, len(h.nodes))
	for id := range h.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if r, ok := h.nodes[id].role.(Runner); ok {
			r.Running(run)
		}
	}
}

// ------------------------------------------------------------------ configuration

func (h *Host) configure(ctx context.Context, payload []byte) {
	c, err := ParseConfig(payload)
	if err != nil {
		h.Logf("%v", err)
		return
	}
	vars := map[int]Var{}
	collectVars(payload, vars)
	h.mu.Lock()
	// the numbers are this configuration's: what is known of a number that names another variable now goes (the
	// full copy that follows fills it); the same configuration again keeps it all, so its copy is no change
	for v, old := range h.vars {
		if now, ok := vars[v]; !ok || !sameVar(old, now) {
			delete(h.values, v)
			delete(h.written, v)
			delete(h.seen, v)
		}
	}
	h.vars = vars
	h.pending = nil
	h.mu.Unlock()
	h.objs.configure(c.Nodes)

	roots := c.Roots()
	keep := map[string]bool{}
	for _, n := range roots {
		keep[n.ID] = true
	}
	// a node that is gone hands its role to a new node of its protocol (the same server under another id keeps its
	// clients); the others are closed before any role starts, so their ports are free
	var spare []*running
	for id, r := range h.nodes {
		if !keep[id] {
			delete(h.nodes, id)
			spare = append(spare, r)
		}
	}
	sort.Slice(spare, func(i, j int) bool { return spare[i].node.ID < spare[j].node.ID })
	for _, n := range roots {
		if h.nodes[n.ID] != nil {
			continue
		}
		for i, r := range spare {
			if r != nil && r.role != nil && r.node.Type == n.Type {
				h.nodes[n.ID] = r
				spare[i] = nil
				break
			}
		}
	}
	for _, r := range spare {
		if r != nil {
			h.close(r)
		}
	}
	for _, n := range roots {
		r := h.nodes[n.ID]
		if r != nil && r.node.Type != n.Type {
			h.close(r)
			r = nil
		}
		if r != nil && Same(r.node, n) {
			continue
		}
		if r == nil {
			r = &running{}
			h.nodes[n.ID] = r
		}
		r.node = n
		r.vars = map[int]bool{}
		for _, v := range n.Vars() {
			r.vars[v] = true
		}
		// a node the program stopped (its object's xEnable FALSE) stays stopped
		if on, known := h.input(n, "XENABLE"); known && on == false {
			h.disable(r)
			continue
		}
		h.start(ctx, r)
	}
}

// start makes the node's role, if it has none, and gives it its configuration. Host goroutine.
func (h *Host) start(ctx context.Context, r *running) {
	n := r.node
	r.err, r.disabled, r.wait = "", false, 0
	fresh := false
	if r.role == nil {
		f, ok := factory(n.Type)
		if !ok {
			r.err = fmt.Sprintf("this fabric program has no protocol %q", n.Type)
			h.Logf("%s: no protocol %q in this program", n.Name, n.Type)
			h.objs.report(n.ID, NodeState{State: StateError, Error: r.err}, false)
			return
		}
		rctx, stop := context.WithCancel(ctx)
		r.ctx, r.stop = rctx, stop
		r.env = &env{h: h}
		h.objs.newRole(n.ID)
		r.role = f(r.env)
		fresh = true
	}
	r.env.set(n.ID, n.Name)
	if rr, ok := r.role.(Runner); ok && fresh && h.stop {
		rr.Running(false) // a new role while the program stops (made again by xEnable, xConfirmError, a new node)
	}
	h.apply(r)
}

// apply gives the role its configuration; when it fails, again later. An error that stays is logged once.
func (h *Host) apply(r *running) {
	n, was := r.node, r.err
	if err := r.role.Apply(r.ctx, n); err != nil {
		r.err = err.Error()
		if r.err != was {
			h.Logf("%s: %v", n.Name, err)
		}
		h.objs.report(n.ID, NodeState{State: StateError, Error: r.err}, false)
		r.wait = min(max(2*r.wait, retryFirst), retryMost)
		r.next = time.Now().Add(r.wait)
		return
	}
	r.err, r.wait = "", 0
	if was != "" {
		h.Logf("%s: runs now", n.Name)
	}
	if !h.objs.byRole(n.ID) || was != "" && h.objs.failedWith(n.ID, was) {
		h.objs.report(n.ID, NodeState{State: StateRunning}, false)
	}
}

// again: the roles whose Apply failed, whose time it is. Host goroutine.
func (h *Host) again(now time.Time) {
	for _, r := range h.nodes {
		if r.role != nil && r.wait > 0 && !now.Before(r.next) {
			h.apply(r)
		}
	}
}

// disable stops the node's role (its connections closed, its ports free) while its object's xEnable is FALSE.
func (h *Host) disable(r *running) {
	h.close(r)
	r.role, r.stop, r.env = nil, nil, nil
	r.disabled, r.err, r.wait = true, "stopped by the program (xEnable FALSE)", 0
	h.objs.report(r.node.ID, NodeState{State: StateDisabled}, false)
}

// input is a BOOL input of the node's object (XENABLE, XCONFIRMERROR) as the program last had it.
func (h *Host) input(n *Node, member string) (value any, known bool) {
	v := n.member(member)
	if v == nil {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	value, known = h.values[v.V]
	return value, known
}

// objectInputs: the program set a node's xEnable (FALSE stops the node, TRUE starts it again) or gave its
// xConfirmError a rising edge (a node with an error starts again). Host goroutine.
func (h *Host) objectInputs(changed []Value) {
	if len(changed) == 0 {
		return
	}
	ids := make([]string, 0, len(h.nodes))
	for id := range h.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		r := h.nodes[id]
		en, ce := r.node.member("XENABLE"), r.node.member("XCONFIRMERROR")
		for _, c := range changed {
			switch {
			case en != nil && c.Var == en.V && c.Value == false && !r.disabled:
				h.Logf("%s: stopped by the program (xEnable FALSE)", r.node.Name)
				h.disable(r)
			case en != nil && c.Var == en.V && c.Value == true && r.disabled:
				h.Logf("%s: started again by the program (xEnable TRUE)", r.node.Name)
				h.start(h.ctx, r)
			case ce != nil && c.Var == ce.V && c.Value == true && !r.disabled && h.objs.failed(id):
				h.Logf("%s: started again by the program (xConfirmError)", r.node.Name)
				h.close(r)
				r.role, r.stop, r.env = nil, nil, nil
				h.start(h.ctx, r)
			}
		}
	}
	// the devices of the roles that switch them (Switcher)
	for _, id := range ids {
		r := h.nodes[id]
		sw, ok := r.role.(Switcher)
		if !ok {
			continue
		}
		for _, d := range r.node.Children {
			en, ce := d.member("XENABLE"), d.member("XCONFIRMERROR")
			for _, c := range changed {
				switch {
				case en != nil && c.Var == en.V && (c.Value == true || c.Value == false):
					sw.Switch(d.ID, c.Value == true)
				case ce != nil && c.Var == ce.V && c.Value == true && h.objs.failed(d.ID):
					if on, known := h.input(d, "XENABLE"); !known || on != false {
						h.Logf("%s: started again by the program (xConfirmError)", d.Name)
						sw.Switch(d.ID, false)
						sw.Switch(d.ID, true)
					}
				}
			}
		}
	}
}

func (h *Host) close(r *running) {
	if r.role != nil {
		r.role.Close()
	}
	if r.stop != nil {
		r.stop()
	}
}

func (h *Host) closeAll() {
	for id, r := range h.nodes {
		h.close(r)
		delete(h.nodes, id)
	}
}

// collectVars finds every variable object of the configuration.
// sameVar: a and b are the same variable of the program, in the same place.
func sameVar(a, b Var) bool {
	return a.Name == b.Name && a.Type == b.Type && a.Length == b.Length && a.Addr == b.Addr &&
		(a.Bit == nil) == (b.Bit == nil) && (a.Bit == nil || *a.Bit == *b.Bit)
}

func collectVars(payload []byte, into map[int]Var) {
	d := json.NewDecoder(bytes.NewReader(payload))
	d.UseNumber()
	var doc any
	if d.Decode(&doc) != nil {
		return
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if _, ok := t["v"]; ok {
				if name, ok := t["name"].(string); ok {
					b, _ := json.Marshal(t)
					var v Var
					if json.Unmarshal(b, &v) == nil {
						v.Name = name
						into[v.V] = v
						return
					}
				}
			}
			for _, e := range t {
				walk(e)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(doc)
}

// ------------------------------------------------------------------ values

func (h *Host) took(payload []byte) {
	raws, err := DecodeValues(payload)
	if err != nil {
		h.Logf("%v", err)
	}
	var changed []Value
	h.mu.Lock()
	for _, r := range raws {
		v, ok := h.vars[r.V]
		if !ok {
			continue
		}
		val, err := Decode(v.Type, r.Data)
		if err != nil {
			continue
		}
		h.values[r.V] = val
		if b, ok := h.seen[r.V]; ok && bytes.Equal(b, r.Data) {
			continue // the runtime sends its whole copy again (a configuration, the program reconnected): not a change
		}
		h.seen[r.V] = append([]byte(nil), r.Data...)
		w, wrote := h.written[r.V]
		changed = append(changed, Value{Var: r.V, Value: val, Echo: wrote && bytes.Equal(w, r.Data)})
	}
	h.mu.Unlock()
	if len(changed) == 0 {
		return
	}
	for _, r := range h.nodes {
		if r.role == nil {
			continue
		}
		var mine []Value
		for _, c := range changed {
			if r.vars[c.Var] {
				mine = append(mine, c)
			}
		}
		if len(mine) > 0 {
			r.role.Changed(mine)
		}
	}
	h.objectInputs(changed)
}

// write queues a value for the program; the writer sends what is queued at once.
func (h *Host) write(v int, value any) error {
	return h.writeAll([]Value{{Var: v, Value: value}})
}

// writeAll queues values for the program together: the writer takes them in one Writes frame. A value that does not
// fit its variable is left out (the first such error is returned).
func (h *Host) writeAll(vals []Value) error {
	var first error
	h.mu.Lock()
	for _, x := range vals {
		v, ok := h.vars[x.Var]
		if !ok {
			first = cmp.Or(first, fmt.Errorf("no variable %d in this configuration", x.Var))
			continue
		}
		b, err := Encode(v.Type, v.Length, x.Value)
		if err != nil {
			first = cmp.Or(first, fmt.Errorf("%s: %w", v.Name, err))
			continue
		}
		h.written[x.Var] = b
		h.pending = append(h.pending, Raw{V: x.Var, Data: b})
	}
	h.mu.Unlock()
	select {
	case h.kick <- struct{}{}:
	default:
	}
	return first
}

func (h *Host) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.kick:
		}
		h.mu.Lock()
		p := h.pending
		h.pending = nil
		h.mu.Unlock()
		if len(p) > 0 {
			_ = h.send(KindWrites, EncodeValues(p))
		}
	}
}

// ------------------------------------------------------------------ status, actions, log

func (h *Host) sendStatus() {
	type node struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Type   string `json:"type"`
		Error  string `json:"error,omitempty"`
		Status any    `json:"status,omitempty"`
	}
	out := struct {
		Version string `json:"version"`
		Nodes   []node `json:"nodes"`
	}{Version: h.Version, Nodes: []node{}}
	for _, r := range h.nodes {
		n := node{ID: r.node.ID, Name: r.node.Name, Type: r.node.Type, Error: r.err}
		if r.role != nil {
			n.Status = r.role.Status()
		}
		out.Nodes = append(out.Nodes, n)
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
	b, err := json.Marshal(out)
	if err == nil {
		_ = h.send(KindStatus, b)
	}
}

// action: "<node id>/<action>" for a node's role.
func (h *Host) action(ctx context.Context, payload []byte) {
	var a struct {
		ID     uint32 `json:"id"`
		Action string `json:"action"`
	}
	answer := func(ok bool, why string) {
		b, _ := json.Marshal(map[string]any{"id": a.ID, "ok": ok, "why": why})
		_ = h.send(KindActionDone, b)
	}
	if err := json.Unmarshal(payload, &a); err != nil {
		return
	}
	id, name, found := strings.Cut(a.Action, "/")
	r := h.nodes[id]
	if !found || r == nil || r.role == nil {
		answer(false, fmt.Sprintf("no protocol node %q running", id))
		return
	}
	act, ok := r.role.(Actor)
	if !ok {
		answer(false, r.node.Name+" has no actions")
		return
	}
	// an action runs beside the host's loop (a file made from a large map takes a while)
	go func() {
		actx, cancel := context.WithTimeout(r.ctx, 25*time.Second)
		defer cancel()
		said, err := act.Act(actx, name)
		if err != nil {
			answer(false, err.Error())
			return
		}
		answer(true, said)
	}()
}

// Logf writes a line to the runtime's log.
func (h *Host) Logf(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	if h.send(KindLog, []byte(s)) != nil {
		log.Print(s) // no runtime to tell: stderr, which the runtime's own log takes
	}
}

func (h *Host) send(kind byte, payload []byte) error {
	b := AppendFrame(nil, kind, payload)
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, err := h.conn.Write(b)
	return err
}

// ------------------------------------------------------------------ a role's environment

type env struct {
	h          *Host
	mu         sync.Mutex
	node, name string
}

func (e *env) set(node, name string) {
	e.mu.Lock()
	e.node, e.name = node, name
	e.mu.Unlock()
}

func (e *env) who() (node, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.node, e.name
}

func (e *env) Write(v int, value any) error { return e.h.write(v, value) }
func (e *env) WriteAll(vals []Value) error  { return e.h.writeAll(vals) }
func (e *env) State(node string, s NodeState) {
	if node == "" {
		node, _ = e.who()
	}
	e.h.objs.report(node, s, true)
}
func (e *env) Value(v int) (any, bool) {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	x, ok := e.h.values[v]
	return x, ok
}
func (e *env) Var(v int) (Var, bool) {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	x, ok := e.h.vars[v]
	return x, ok
}
func (e *env) Logf(format string, a ...any) {
	_, name := e.who()
	e.h.Logf(name+": "+format, a...)
}
func (e *env) Home() string { return e.h.Dir }
func (e *env) Dir() string {
	if e.h.Dir == "" {
		return ""
	}
	node, _ := e.who()
	d := filepath.Join(e.h.Dir, "nodes", node)
	if err := os.MkdirAll(d, 0o750); err != nil {
		return ""
	}
	return d
}
func (e *env) File(name string, data []byte) error {
	if e.h.Dir == "" {
		return errors.New("the runtime gave no folder for files")
	}
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("file name %q", name)
	}
	d := filepath.Join(e.h.Dir, "files")
	if err := os.MkdirAll(d, 0o750); err != nil {
		return err
	}
	tmp := filepath.Join(d, "."+name+".tmp")
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(d, name))
}
