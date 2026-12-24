// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// request is one line on stdin.
type request struct {
	ID      json.RawMessage `json:"id"`
	Cmd     string          `json:"cmd"`
	Session string          `json:"session"`
	setup
	// Mode is "program" (forwarded ports, no rights needed) or "adapter" (every program reaches the other end).
	Mode string `json:"mode"`
	To   string `json:"to"`
	Port int    `json:"port"`
}

type answer struct {
	ID     json.RawMessage `json:"id"`
	OK     bool            `json:"ok"`
	Result any             `json:"result,omitempty"`
	*fault
}

type stateEvent struct {
	Event   string `json:"event"`
	Session string `json:"session"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

const (
	stateNew        = "new"
	stateOpening    = "opening"
	stateConnecting = "connecting"
	stateConnected  = "connected"
	stateEnded      = "ended"

	modeProgram = "program"
	modeAdapter = "adapter"

	maxLine = 1 << 20
)

type forwarded struct {
	Port int    `json:"port"`
	To   string `json:"to"`
	l    net.Listener
}

type session struct {
	name     string
	key      vpn.Key
	state    string
	mode     string
	setup    setup
	t        tunnel
	dial     func(ctx context.Context, network, address string) (net.Conn, error)
	ctx      context.Context
	cancel   context.CancelFunc
	forwards map[int]forwarded
}

type status struct {
	State         string      `json:"state"`
	Mode          string      `json:"mode,omitempty"`
	Adapter       string      `json:"adapter,omitempty"`
	LastHandshake *time.Time  `json:"lastHandshake,omitempty"`
	Received      uint64      `json:"received"`
	Sent          uint64      `json:"sent"`
	Forwards      []forwarded `json:"forwards"`
}

// client serves the sessions of one program that started it.
type client struct {
	out      *json.Encoder
	outMu    sync.Mutex
	mu       sync.Mutex
	sessions map[string]*session
	work     sync.WaitGroup
	rights   func() bool
	start    starter
	// open opens an adapter in this process.
	open func(vpn.ClientConfig) (tunnel, error)
}

func newClient(out io.Writer) *client {
	return &client{out: json.NewEncoder(out), sessions: map[string]*session{}, rights: hasRights, start: startElevated, open: openAdapter}
}

func runClient(in io.Reader, out io.Writer) int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	c := newClient(out)
	read := make(chan struct{})
	go func() { c.serve(in); close(read) }()
	select {
	case <-read:
	case <-sig:
	}
	c.end()
	return 0
}

func (c *client) say(v any) {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	_ = c.out.Encode(v)
}

func (c *client) event(s *session, state string, f *fault) {
	e := stateEvent{Event: "state", Session: s.name, State: state}
	if f != nil {
		e.Code, e.Reason = f.Code, f.Text
	}
	c.say(e)
}

// serve answers requests until `in` ends. They are taken in order; opening and closing a session take a while and are
// answered when done, others meanwhile.
func (c *client) serve(in io.Reader) {
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, maxLine)
	for lines.Scan() {
		if len(lines.Bytes()) == 0 {
			continue
		}
		var r request
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
			c.reply(r, nil, failed(codeBadRequest, "The request cannot be read: "+err.Error()))
			continue
		}
		c.handle(r)
	}
}

func (c *client) reply(r request, result any, err error) {
	if err != nil {
		c.say(answer{ID: r.ID, fault: faultOf(err, codeFailed)})
		return
	}
	if result == nil {
		result = struct{}{}
	}
	c.say(answer{ID: r.ID, OK: true, Result: result})
}

func (c *client) handle(r request) {
	if r.Session == "" {
		c.reply(r, nil, failed(codeBadRequest, "The request names no session."))
		return
	}
	switch r.Cmd {
	case "key":
		k, err := c.key(r)
		c.reply(r, k, err)
	case "up":
		s, key, err := c.begin(r)
		if err != nil {
			c.reply(r, nil, err)
			return
		}
		c.work.Go(func() { c.up(r, s, key) })
	case "forward":
		p, err := c.forward(r)
		c.reply(r, p, err)
	case "unforward":
		c.reply(r, nil, c.unforward(r))
	case "status":
		// An adapter process is asked, which may take its time.
		c.work.Go(func() {
			s, err := c.status(r)
			c.reply(r, s, err)
		})
	case "down":
		s := c.take(r.Session, nil)
		if s == nil {
			c.reply(r, nil, noSession(r.Session))
			return
		}
		c.work.Go(func() {
			c.finish(s, failed(codeClosed, "The session was closed."))
			c.reply(r, nil, nil)
		})
	default:
		c.reply(r, nil, failed(codeBadRequest, fmt.Sprintf("There is no command %q.", r.Cmd)))
	}
}

func noSession(name string) error {
	return failed(codeNoSession, fmt.Sprintf("There is no session %q.", name))
}

// key makes a session with a key of its own, which stays in this program, and gives the public one.
func (c *client) key(r request) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[r.Session]
	if s == nil {
		k, err := vpn.NewKey()
		if err != nil {
			return nil, err
		}
		s = &session{name: r.Session, key: k, state: stateNew, forwards: map[int]forwarded{}}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		c.sessions[r.Session] = s
	}
	return map[string]string{"publicKey": s.key.Public().String()}, nil
}

// begin marks a session as being opened and gives its key, which the session forgets when it is closed meanwhile.
func (c *client) begin(r request) (*session, vpn.Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[r.Session]
	switch {
	case s == nil:
		return nil, vpn.Key{}, noSession(r.Session)
	case s.state != stateNew:
		return nil, vpn.Key{}, failed(codeAlreadyUp, fmt.Sprintf("The session %q is open already, or being opened.", r.Session))
	case r.Mode != modeProgram && r.Mode != modeAdapter:
		return nil, vpn.Key{}, failed(codeBadRequest, `The mode is "program" or "adapter".`)
	}
	if _, err := r.setup.config(s.key); err != nil {
		return nil, vpn.Key{}, faultOf(err, codeBadRequest)
	}
	s.state, s.mode, s.setup = stateOpening, r.Mode, r.setup
	return s, s.key, nil
}

// up opens the session, answers, and then follows it to its end.
func (c *client) up(r request, s *session, key vpn.Key) {
	t, err := c.connect(s, key)
	c.mu.Lock()
	closed := s.ctx.Err() != nil
	switch {
	case closed && t != nil:
		err = failed(codeCancelled, "The session was closed before it was open.")
	case err != nil:
		// The key stays, so that the same session can be tried again.
		s.state = stateNew
	default:
		s.state, s.t = stateConnecting, t
	}
	if err == nil {
		c.reply(r, map[string]string{"mode": s.mode, "adapter": t.adapter()}, nil)
		c.event(s, stateConnecting, nil)
	}
	c.mu.Unlock()
	if err != nil {
		if t != nil {
			t.close()
		}
		c.reply(r, nil, err)
		return
	}
	f := t.follow(func(up bool) { c.changed(s, up) })
	if f != nil && c.take(s.name, s) != nil {
		c.finish(s, f)
	}
}

func (c *client) connect(s *session, key vpn.Key) (tunnel, error) {
	cfg, err := s.setup.config(key)
	if err != nil {
		return nil, err
	}
	if s.mode == modeProgram {
		t, v, err := openProgram(cfg)
		if err != nil {
			return nil, err
		}
		s.dial = v.Dial
		return t, nil
	}
	s.dial = (&net.Dialer{}).DialContext
	if c.rights() {
		return c.open(cfg)
	}
	// What needs no rights to find out is found out before the person is asked for them.
	if err := vpn.CheckAdapter(cfg); err != nil {
		return nil, err
	}
	at, err := vpn.ResolveServer(s.setup.Server)
	if err != nil {
		return nil, err
	}
	given := s.setup
	given.Server = at.String()
	return openElevated(s.ctx, given, key, c.start)
}

func (c *client) changed(s *session, up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions[s.name] != s {
		return
	}
	if up {
		s.state = stateConnected
		c.event(s, stateConnected, nil)
		return
	}
	s.state = stateConnecting
	c.event(s, stateConnecting, failed("silent", "The other end has not answered for a while."))
}

// take removes a session from the list, for the one who ends it; nil: it is not there, or not `only` any more.
func (c *client) take(name string, only *session) *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[name]
	if s == nil || only != nil && s != only {
		return nil
	}
	delete(c.sessions, name)
	s.cancel()
	return s
}

// finish ends a session that take gave, its forwarded ports first.
func (c *client) finish(s *session, why *fault) {
	c.mu.Lock()
	t := s.t
	for _, f := range s.forwards {
		f.l.Close()
	}
	clear(s.forwards)
	clear(s.key[:])
	c.mu.Unlock()
	if t != nil {
		t.close()
		c.event(s, stateEnded, why)
	}
}

func (c *client) forward(r request) (any, error) {
	to, err := netip.ParseAddrPort(r.To)
	if err != nil || !to.Addr().Is4() || to.Port() == 0 {
		return nil, failed(codeBadRequest, fmt.Sprintf("%q is not an address and port, such as 192.168.1.10:5020.", r.To))
	}
	if r.Port < 0 || r.Port > 65535 {
		return nil, failed(codeBadRequest, fmt.Sprintf("%d is not a port.", r.Port))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[r.Session]
	switch {
	case s == nil:
		return nil, noSession(r.Session)
	case s.t == nil:
		return nil, notUp(r.Session)
	case !s.setup.reaches(to.Addr()):
		return nil, failed(codeOutside, fmt.Sprintf("%s is not on a network of this session.", to.Addr()))
	}
	l, err := vpn.Forward(s.ctx, r.Port, to.String(), s.dial)
	if err != nil {
		if r.Port == 0 {
			return nil, err
		}
		return nil, failed(codePort, fmt.Sprintf("Port %d of this computer is in use, or not for this user: %v.", r.Port, err))
	}
	port := l.Addr().(*net.TCPAddr).Port
	s.forwards[port] = forwarded{Port: port, To: to.String(), l: l}
	return map[string]int{"port": port}, nil
}

func notUp(name string) error {
	return failed(codeNotUp, fmt.Sprintf("The session %q is not open yet.", name))
}

func (c *client) unforward(r request) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[r.Session]
	if s == nil {
		return noSession(r.Session)
	}
	f, ok := s.forwards[r.Port]
	if !ok {
		return failed(codePort, fmt.Sprintf("Port %d is not one this session forwards.", r.Port))
	}
	delete(s.forwards, r.Port)
	return f.l.Close()
}

func (c *client) status(r request) (any, error) {
	c.mu.Lock()
	s := c.sessions[r.Session]
	if s == nil {
		c.mu.Unlock()
		return nil, noSession(r.Session)
	}
	st := status{State: s.state, Mode: s.mode, Forwards: []forwarded{}}
	for _, f := range s.forwards {
		st.Forwards = append(st.Forwards, f)
	}
	t := s.t
	c.mu.Unlock()
	sort.Slice(st.Forwards, func(a, b int) bool { return st.Forwards[a].Port < st.Forwards[b].Port })
	if t == nil {
		return st, nil
	}
	st.Adapter = t.adapter()
	l, err := t.link()
	if err != nil {
		return nil, err
	}
	if st.Received, st.Sent = l.Received, l.Sent; !l.LastHandshake.IsZero() {
		at := l.LastHandshake.UTC()
		st.LastHandshake = &at
	}
	return st, nil
}

// end closes every session and waits until all of it is gone.
func (c *client) end() {
	c.mu.Lock()
	var names []string
	for n := range c.sessions {
		names = append(names, n)
	}
	c.mu.Unlock()
	for _, n := range names {
		if s := c.take(n, nil); s != nil {
			c.work.Go(func() { c.finish(s, failed(codeClosed, "The session was closed.")) })
		}
	}
	c.work.Wait()
}
