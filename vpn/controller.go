// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// lookEvery is how often an open session looks at its own tunnel: WireGuard tells nobody when it connects.
	lookEvery = time.Second
	// idleEnd is how long a session waits for the other end, at its start and after it went away.
	idleEnd = 10 * time.Minute
	// unmetKept is how long a session nobody has come to yet keeps its place from the next person: longer than a gateway
	// takes to start again and WireGuard to try once more.
	unmetKept = 90 * time.Second
	// MaxSeconds is the longest one session lasts without being extended.
	MaxSeconds      = 24 * 60 * 60
	defaultSessions = 4
	// leftFor is how long a session whose end was asked for may still bring something that was on its way.
	leftFor = 5 * time.Second
	// wrongEvery is how often wrong passwords are written into the log.
	wrongEvery = time.Minute
)

// tunnel is the address block of the tunnel's own addresses: set aside for carriers, never met on a plant's network.
var tunnel = netip.MustParsePrefix("100.64.0.0/10")

// Offer is what a device lets people reach, as it is set at the device.
type Offer struct {
	// Allowed is the device's switch: off, every session is refused and the open ones end.
	Allowed bool
	// Networks people may reach; nil: those the device is on (OwnNetworks). Empty: none, only the device itself.
	Networks []Network
	// Ports of the device itself.
	Ports []Port
	// Services are what may be used of the machines on Networks; nil: everything.
	Services []Service
	// Device is what the device goes by: its MQTT login's topic prefix. One with a Guard needs it.
	Device string
	// Host is the address the device reaches its MQTT broker at: where a server given as ":port" is.
	Host string
}

// Guard checks what is asked of a device with a password. A device without one needs no Guard.
type Guard interface {
	// Challenge is what the person's program needs to sign one open, extend or close (JSON, passed on as it is).
	Challenge() (any, error)
	// CheckOpen accepts a signed open, once; CheckExtend a signed extend, CheckClose a signed close. ErrWrong: the
	// password is; ErrWait: it was not looked at.
	CheckOpen(s Signed) error
	CheckExtend(s Signed) error
	CheckClose(s Signed) error
	// Seal proves an answer to the program that signed.
	Seal(answer string, s Signed) (string, error)
}

// Controller opens and closes a device's sessions as it is asked (wire.go).
type Controller struct {
	offer    func() Offer
	guard    Guard
	changed  func(State)
	logf     func(string, ...any)
	mu       sync.Mutex
	sessions map[string]*session
	max      int
	// tell keeps the States in their order without holding mu while they are told.
	tell sync.Mutex
	// open is NewSite, or a test's own.
	open func(SiteConfig) (siteEnd, error)
	now  func() time.Time
	idle time.Duration
	// wrongs since the log last said so, at said.
	wrongs int
	said   time.Time
}

type siteEnd interface {
	Link() Link
	Connections() int
	Close()
}

type session struct {
	id, who  string
	nets     []string
	ports    []Port
	services []Service
	site     siteEnd
	state    string
	until    time.Time
	opened   time.Time
	heard    time.Time
	met      bool // the other end was there once
	// received so far, and when it last became more. left: when somebody who did not sign asked for its end; zero: nobody,
	// or the other end was heard after that.
	received uint64
	came     time.Time
	left     time.Time
	stays    bool
	stop     chan struct{}
}

// NewController answers for a device: `offer` is asked at each request, `changed` told each State (nil Guard: no
// password).
func NewController(offer func() Offer, guard Guard, changed func(State), logf func(string, ...any)) *Controller {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Controller{
		offer: offer, guard: guard, changed: changed, logf: logf, sessions: map[string]*session{}, max: defaultSessions,
		open: func(c SiteConfig) (siteEnd, error) { return NewSite(c) }, now: time.Now, idle: idleEnd,
	}
}

type refusal struct{ code, text string }

func (r *refusal) Error() string { return r.text }

func refuse(code, format string, a ...any) error { return &refusal{code, fmt.Sprintf(format, a...)} }

// Handle answers one request, given and answered as JSON.
func (c *Controller) Handle(payload []byte) []byte {
	var r Request
	if err := json.Unmarshal(payload, &r); err != nil || r.Cmd == "" {
		return reply(Answer{CorrID: r.CorrID, Error: "This is not a request.", Code: CodeInvalid})
	}
	result, err := c.Do(r.Cmd, r.Args)
	a := Answer{CorrID: r.CorrID, OK: err == nil, Result: result}
	if err != nil {
		a.Result, a.Error, a.Code = nil, err.Error(), CodeOf(err)
	}
	return reply(a)
}

func reply(a Answer) []byte { b, _ := json.Marshal(a); return b }

// CodeOf is the code of an error of Do.
func CodeOf(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return CodeFailed
}

// Do carries out one command.
func (c *Controller) Do(cmd string, args json.RawMessage) (any, error) {
	switch cmd {
	case "get":
		st := c.State()
		if c.guard != nil {
			for i := range st.Sessions {
				st.Sessions[i].Who = ""
			}
		}
		return st, nil
	case "challenge":
		if c.guard == nil {
			return nil, refuse(CodeInvalid, "This device has no password.")
		}
		return c.guard.Challenge()
	case "open":
		return c.takeOpen(args)
	case "extend":
		return c.takeExtend(args)
	case "close":
		return c.takeClose(args)
	}
	return nil, refuse(CodeInvalid, "%q is not a command of remote access.", cmd)
}

// signed reads what a person's program signed, after `check` took the signature.
func (c *Controller) signed(args json.RawMessage, check func(Signed) error) (Signed, error) {
	var s Signed
	if err := json.Unmarshal(args, &s); err != nil || s.Offer == "" || s.Proof == "" {
		return s, refuse(CodePassword, "This device asks for its password.")
	}
	err := check(s)
	if errors.Is(err, ErrWait) {
		return s, refuse(CodeWait, "Wrong passwords were tried at this device just now, so it looks at one a second. Try again.")
	}
	if errors.Is(err, ErrWrong) {
		c.wrong()
	}
	if err != nil {
		return s, refuse(CodePassword, "The device did not accept the password: %v", err)
	}
	return s, nil
}

// wrong says in the log that somebody tries passwords, not at each of them.
func (c *Controller) wrong() {
	c.mu.Lock()
	c.wrongs++
	n, now := c.wrongs, c.now()
	quiet := !c.said.IsZero() && now.Sub(c.said) < wrongEvery
	if !quiet {
		c.wrongs, c.said = 0, now
	}
	c.mu.Unlock()
	if !quiet {
		c.logf("remote access: wrong password (%d since this was last said)", n)
	}
}

// takeClose ends a session. A device with a password ends a live one only for somebody who knows it: a close that is not
// signed counts once the other end is silent (watch).
func (c *Controller) takeClose(args json.RawMessage) (any, error) {
	unsigned := c.guard != nil
	var s Signed
	if c.guard != nil && json.Unmarshal(args, &s) == nil && s.Proof != "" {
		if _, err := c.signed(args, c.guard.CheckClose); err != nil {
			return nil, err
		}
		unsigned, args = false, json.RawMessage(s.Offer)
	}
	var e Close
	if err := json.Unmarshal(args, &e); err != nil {
		return nil, refuse(CodeInvalid, "This is not a request to end a session.")
	}
	if unsigned {
		c.mu.Lock()
		defer c.mu.Unlock()
		one := c.sessions[e.Session]
		if one == nil {
			return nil, refuse(CodeNoSession, "The session has ended already.")
		}
		one.left = c.now()
		return map[string]any{}, nil
	}
	if c.guard != nil {
		if err := c.forThis(e.Device); err != nil {
			return nil, err
		}
	}
	if !c.end(e.Session, EndClosed) {
		return nil, refuse(CodeNoSession, "The session has ended already.")
	}
	return map[string]any{}, nil
}

// Close ends a session for somebody at the device itself; false: there is none by that id.
func (c *Controller) Close(session string) bool { return c.end(session, EndClosed) }

// forThis refuses a request made for another device. What a password signed must name this one.
func (c *Controller) forThis(device string) error {
	own := c.offer().Device
	switch {
	case c.guard != nil && own == "":
		return refuse(CodeFailed, "This device does not know its own name, so it cannot check who the request is for.")
	case device != own && (c.guard != nil || device != "" && own != ""):
		return refuse(CodeInvalid, "This request is for another device.")
	}
	return nil
}

func (c *Controller) takeExtend(args json.RawMessage) (any, error) {
	if c.guard != nil {
		s, err := c.signed(args, c.guard.CheckExtend)
		if err != nil {
			return nil, err
		}
		args = json.RawMessage(s.Offer)
	}
	var e Extend
	if err := json.Unmarshal(args, &e); err != nil {
		return nil, refuse(CodeInvalid, "This is not a request to extend a session.")
	}
	if err := c.forThis(e.Device); err != nil {
		return nil, err
	}
	return c.extend(e)
}

// openNames are the names an Open is written with.
var openNames = []string{"session", "server", "peerKey", "address", "peerAddress", "seconds", "stays", "networks", "ports", "who", "device"}

func readOpen(args json.RawMessage, o *Open) error {
	var said map[string]json.RawMessage
	if err := json.Unmarshal(args, &said); err != nil {
		return errors.New("it cannot be read")
	}
	for name, v := range said {
		if !slices.Contains(openNames, name) {
			return fmt.Errorf("this device does not know %q", name)
		}
		if string(v) == "null" {
			return fmt.Errorf("%q has no value", name)
		}
	}
	if err := json.Unmarshal(args, o); err != nil {
		return errors.New("it cannot be read")
	}
	return nil
}

func (c *Controller) takeOpen(args json.RawMessage) (any, error) {
	var s Signed
	if c.guard != nil {
		var err error
		if s, err = c.signed(args, c.guard.CheckOpen); err != nil {
			return nil, err
		}
		args = json.RawMessage(s.Offer)
	}
	var o Open
	if err := readOpen(args, &o); err != nil {
		return nil, refuse(CodeInvalid, "This is not a request to open a session: %v", err)
	}
	if err := c.forThis(o.Device); err != nil {
		return nil, err
	}
	opened, err := c.openSession(o)
	if err != nil {
		return nil, err
	}
	if c.guard == nil {
		return opened, nil
	}
	b, _ := json.Marshal(opened)
	seal, err := c.guard.Seal(string(b), s)
	if err != nil {
		c.end(o.Session, EndStopped)
		return nil, refuse(CodeFailed, "The device could not sign its answer: %v", err)
	}
	return Sealed{Answer: string(b), Seal: seal}, nil
}

func tunnelAddress(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	return a, err == nil && tunnel.Contains(a)
}

// offered is what the device offers, its own networks filled in.
func (c *Controller) offered() Offer {
	o := c.offer()
	if o.Networks == nil {
		o.Networks = OwnNetworks()
	}
	if o.Networks == nil {
		o.Networks = []Network{}
	}
	if o.Ports == nil {
		o.Ports = []Port{}
	}
	return o
}

func (c *Controller) openSession(o Open) (*Opened, error) {
	of := c.offered()
	if !of.Allowed {
		return nil, refuse(CodeOff, "Remote access is switched off at this device.")
	}
	peer, err := ParseKey(o.PeerKey)
	addr, okA := tunnelAddress(o.Address)
	peerAddr, okP := tunnelAddress(o.PeerAddress)
	if err != nil || o.Session == "" || !okA || !okP || addr == peerAddr {
		return nil, refuse(CodeInvalid, "This is not a request to open a session.")
	}
	if o.Seconds < 1 || o.Seconds > MaxSeconds {
		return nil, refuse(CodeInvalid, "A session lasts from a second to 24 hours.")
	}
	server, err := serverAt(o.Server, of.Host)
	if err != nil {
		return nil, err
	}
	nets, err := narrow(of.Networks, o.Networks)
	if err != nil {
		return nil, refuse(CodeInvalid, "%v", err)
	}
	ports, err := narrowPorts(of.Ports, o.Ports)
	if err != nil {
		return nil, refuse(CodeInvalid, "%v", err)
	}
	c.makeRoom()
	c.mu.Lock()
	if _, there := c.sessions[o.Session]; there {
		c.mu.Unlock()
		return nil, refuse(CodeInvalid, "This session is open already.")
	}
	if len(c.sessions) >= c.max {
		c.mu.Unlock()
		return nil, refuse(CodeBusy, "%d people are connected already, as many as this device takes.", c.max)
	}
	now := c.now()
	s := &session{id: o.Session, who: o.Who, nets: cidrs(nets), ports: ports, services: of.Services, state: StateConnecting, until: now.Add(time.Duration(o.Seconds) * time.Second), opened: now, heard: now, came: now, stays: o.Stays, stop: make(chan struct{})}
	c.sessions[o.Session] = s
	c.mu.Unlock()

	// A change of the settings after the look above did not see this session, so it is looked at again.
	if !c.offered().covers(s) {
		c.end(o.Session, EndStopped)
		return nil, refuse(CodeOff, "Remote access was switched off, or changed, at this device while the session opened.")
	}
	key, err := NewKey()
	var site siteEnd
	if err == nil {
		site, err = c.open(SiteConfig{Key: key, PeerKey: peer, Server: server, Address: addr, PeerAddress: peerAddr, Networks: nets, Ports: ports, Services: of.Services, Logf: c.logf})
	}
	c.mu.Lock()
	still := c.sessions[o.Session] == s
	if err != nil || !still {
		if still {
			delete(c.sessions, o.Session)
		}
		c.mu.Unlock()
		if err != nil {
			return nil, refuse(CodeFailed, "The tunnel could not be opened: %v", err)
		}
		site.Close()
		return nil, refuse(CodeNoSession, "The session was ended while it opened.")
	}
	s.site = site
	c.mu.Unlock()
	c.logf("remote access opened by %s for %s through %s", someone(o.Who), time.Duration(o.Seconds)*time.Second, server)
	go c.watch(s)
	c.told()
	return &Opened{Session: o.Session, Key: key.Public().String(), Networks: nets, Ports: ports, Seconds: o.Seconds}, nil
}

// makeRoom ends the oldest session nobody ever came to when all places are taken: what became of its server's side or its
// person is not known here, and the next one is there.
func (c *Controller) makeRoom() {
	c.mu.Lock()
	var old *session
	if len(c.sessions) >= c.max {
		for _, s := range c.sessions {
			if s.stays || s.met || s.site == nil || c.now().Sub(s.opened) < unmetKept || s.site.Link().Up {
				continue
			}
			if old == nil || s.opened.Before(old.opened) {
				old = s
			}
		}
	}
	c.mu.Unlock()
	if old != nil {
		c.end(old.id, EndIdle)
	}
}

func someone(who string) string {
	if who == "" {
		return "someone"
	}
	return who
}

// narrowPorts is the ports of a session: all that are offered, or those of them that are asked for.
func narrowPorts(offered []Port, asked []uint16) ([]Port, error) {
	if asked == nil {
		return offered, nil
	}
	out := []Port{}
	for _, n := range asked {
		i := slices.IndexFunc(offered, func(p Port) bool { return p.Port == n })
		if i < 0 {
			return nil, fmt.Errorf("port %d is not one this device offers", n)
		}
		out = append(out, offered[i])
	}
	return out, nil
}

// serverAt is the server's address, the host filled in where the request leaves it to the device.
func serverAt(server, host string) (string, error) {
	h, p, err := net.SplitHostPort(server)
	if err != nil || p == "" {
		return "", refuse(CodeInvalid, "%q is not a VPN server's address.", server)
	}
	if h == "" {
		if h = strings.TrimSpace(host); h == "" {
			return "", refuse(CodeInvalid, "The VPN server's address is not known: set it at the server.")
		}
	}
	return net.JoinHostPort(h, p), nil
}

func (c *Controller) extend(e Extend) (any, error) {
	if e.Seconds < 1 || e.Seconds > MaxSeconds {
		return nil, refuse(CodeInvalid, "A session lasts from a second to 24 hours.")
	}
	c.mu.Lock()
	s := c.sessions[e.Session]
	if s != nil {
		s.until = c.now().Add(time.Duration(e.Seconds) * time.Second)
	}
	c.mu.Unlock()
	if s == nil {
		return nil, refuse(CodeNoSession, "The session has ended already.")
	}
	c.told()
	return map[string]any{"seconds": e.Seconds}, nil
}

// watch follows one session until it ends.
func (c *Controller) watch(s *session) {
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-tick.C:
		}
		link, now := s.site.Link(), c.now()
		c.mu.Lock()
		was, until := s.state, s.until
		if link.Up {
			s.state, s.heard, s.met = StateConnected, now, true
		} else {
			s.state = StateConnecting
		}
		if link.Received != s.received {
			s.received, s.came = link.Received, now
			if now.Sub(s.left) > leftFor {
				s.left = time.Time{}
			}
		}
		changed, away := s.state != was, !s.stays && now.Sub(s.heard) > c.idle
		closed := !s.left.IsZero() && now.Sub(s.came) > knockAfter // (a live end sends at least its keepalives)
		c.mu.Unlock()
		switch {
		case !now.Before(until):
			c.end(s.id, EndTime)
			return
		case closed:
			c.end(s.id, EndClosed)
			return
		case away:
			c.end(s.id, EndIdle)
			return
		case changed:
			c.told()
		}
	}
}

// end closes a session and says why; false: there is none by that id.
func (c *Controller) end(id, reason string) bool {
	c.mu.Lock()
	s := c.sessions[id]
	delete(c.sessions, id)
	c.mu.Unlock()
	if s == nil {
		return false
	}
	close(s.stop)
	last := SessionState{Session: s.id, State: StateEnded, Who: s.who, Reason: reason}
	if s.site != nil {
		l := s.site.Link()
		last.Received, last.Sent = l.Received, l.Sent
		s.site.Close()
	}
	c.logf("remote access of %s ended (%s): %d bytes in, %d bytes out", someone(s.who), reason, last.Received, last.Sent)
	c.told(last)
	return true
}

// State is how the device's remote access is now.
func (c *Controller) State() State {
	o := c.offered()
	st := State{Supported: true, Stays: true, Allowed: o.Allowed, Password: c.guard != nil, Networks: o.Networks, Ports: o.Ports, Sessions: []SessionState{}}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sessions {
		v := SessionState{Session: s.id, State: s.state, Who: s.who, SecondsLeft: int(s.until.Sub(c.now()).Round(time.Second) / time.Second)}
		if s.site != nil {
			l := s.site.Link()
			v.Received, v.Sent, v.Connections = l.Received, l.Sent, s.site.Connections()
		}
		st.Sessions = append(st.Sessions, v)
	}
	sort.Slice(st.Sessions, func(a, b int) bool { return st.Sessions[a].Session < st.Sessions[b].Session })
	return st
}

// told says how things are now, with the sessions that have just ended.
func (c *Controller) told(ended ...SessionState) {
	if c.changed == nil {
		return
	}
	c.tell.Lock()
	defer c.tell.Unlock()
	st := c.State()
	st.Sessions = append(st.Sessions, ended...)
	c.changed(st)
}

func cidrs(nets []Network) []string {
	out := make([]string, len(nets))
	for i, n := range nets {
		out[i] = n.CIDR
	}
	return out
}

// covers says whether an offer still holds for a session: switched on, with every network and port the session reaches
// and the services it was opened with.
func (o Offer) covers(s *session) bool {
	if _, err := narrow(o.Networks, s.nets); err != nil || !o.Allowed || (o.Services == nil) != (s.services == nil) || !slices.Equal(o.Services, s.services) {
		return false
	}
	for _, p := range s.ports {
		if !slices.ContainsFunc(o.Ports, func(q Port) bool { return q.Port == p.Port }) {
			return false
		}
	}
	return true
}

// Changed is called when the device's own settings changed: switched off, the open sessions end, and so does one that
// reaches a network or a port no longer offered.
func (c *Controller) Changed() {
	of := c.offered()
	if !of.Allowed {
		c.Stop()
	}
	var gone []string
	c.mu.Lock()
	for id, s := range c.sessions {
		if !of.covers(s) {
			gone = append(gone, id)
		}
	}
	c.mu.Unlock()
	for _, id := range gone {
		c.end(id, EndStopped)
	}
	c.told()
}

// Stop ends every session.
func (c *Controller) Stop() {
	c.mu.Lock()
	ids := make([]string, 0, len(c.sessions))
	for id := range c.sessions {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	for _, id := range ids {
		c.end(id, EndStopped)
	}
}

// Open is how many sessions are open.
func (c *Controller) Open() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.sessions) }
