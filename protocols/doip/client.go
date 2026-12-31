// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package doip

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

const (
	dialTimeout = 5 * time.Second
	// takeTimeout is how long the vehicle has to say that it took a message, and to answer a request of its own (A_DoIP_Ctrl).
	takeTimeout = 2 * time.Second
	// idleAfter is when a connection nobody asks anything on says that it is still there: the vehicle ends one after 5 minutes.
	idleAfter = time.Minute
	// goneAfter is how long a vehicle that is unplugged is still taken to be there.
	goneAfter = 10 * time.Second
	// queued is how many answers wait to be taken; the oldest goes first when more come.
	queued = 16
)

// Endpoint is the part of a connection's config bag that names the vehicle (edge-contract's DoIP fields).
type Endpoint struct {
	Host string `json:"doipHost"`
	// Port: 0 is the standard's, 13400, or 3496 with TLS.
	Port int `json:"doipPort"`
	// Tester is the logical address the gateway asks as ("": 0E80).
	Tester string `json:"doipTester"`
	// Activation is the kind of routing activation: 0 the usual one, 1 the emissions diagnostics', others the maker's.
	Activation int    `json:"doipActivation"`
	TLS        bool   `json:"doipTls"`
	CaPem      string `json:"caPem"`
	ServerName string `json:"serverName"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`

	tester uint16
	tls    *tls.Config
}

// Check says what is missing or wrong, and fills in what was left out.
func (e *Endpoint) Check() error {
	e.Host = strings.TrimSpace(e.Host)
	switch {
	case e.Host == "":
		return errors.New("the vehicle's address is not set")
	case e.Port < 0 || e.Port > 65535:
		return fmt.Errorf("the vehicle's port is 1 to 65535, not %d", e.Port)
	case e.Activation < 0 || e.Activation > 255:
		return fmt.Errorf("a routing activation is 0 to 255, not %d", e.Activation)
	}
	if e.Port == 0 {
		e.Port = Port
		if e.TLS {
			e.Port = TLSPort
		}
	}
	var err error
	if e.tester, err = ParseAddress(cmp.Or(strings.TrimSpace(e.Tester), "0E80")); err != nil {
		return err
	}
	if !e.TLS {
		return nil
	}
	e.tls = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cmp.Or(strings.TrimSpace(e.ServerName), e.Host)}
	if strings.TrimSpace(e.CaPem) != "" {
		e.tls.RootCAs = x509.NewCertPool()
		if !e.tls.RootCAs.AppendCertsFromPEM([]byte(e.CaPem)) {
			return errors.New("the vehicle's CA is not a PEM certificate")
		}
	}
	if strings.TrimSpace(e.CertPem) != "" || strings.TrimSpace(e.KeyPem) != "" {
		pair, err := tls.X509KeyPair([]byte(e.CertPem), []byte(e.KeyPem))
		if err != nil {
			return fmt.Errorf("the gateway's certificate and key: %w", err)
		}
		e.tls.Certificates = []tls.Certificate{pair}
	}
	return nil
}

// Address is the vehicle's host and port.
func (e *Endpoint) Address() string { return net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) }

func (e *Endpoint) key() string {
	return fmt.Sprintf("%s %04X %d %v %q %q %q", e.Address(), e.tester, e.Activation, e.TLS, e.CaPem, e.ServerName, e.CertPem)
}

// shared are the program's connections. A vehicle takes one from each tester address, so a connection, and a browse or a
// test beside it, are on the same one.
var shared = struct {
	sync.Mutex
	of map[string]*slot
}{of: map[string]*slot{}}

type slot struct {
	mu    sync.Mutex // held while it is opened
	wire  *wire
	users int
}

// Client is a tester's connection to a vehicle.
type Client struct {
	w    *wire
	key  string
	slot *slot
	once sync.Once
}

// Dial reaches the vehicle and has it route diagnostics.
func Dial(ctx context.Context, e Endpoint) (*Client, error) {
	key := e.key()
	shared.Lock()
	s := shared.of[key]
	if s == nil {
		s = &slot{}
		shared.of[key] = s
	}
	s.users++
	shared.Unlock()
	c := &Client{key: key, slot: s}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wire == nil || s.wire.ended() {
		w, err := dial(ctx, &e, version2012)
		if errors.Is(err, errPattern) {
			w, err = dial(ctx, &e, version2019) // one that takes only the newer edition's messages
		}
		if err != nil {
			c.leave()
			return nil, err
		}
		s.wire = w
	}
	c.w = s.wire
	return c, nil
}

// leave gives up the slot, and says whether nobody has it any more.
func (c *Client) leave() bool {
	shared.Lock()
	defer shared.Unlock()
	c.slot.users--
	if c.slot.users > 0 {
		return false
	}
	delete(shared.of, c.key)
	return true
}

// Close ends the connection, when nobody else is on it.
func (c *Client) Close() error {
	c.once.Do(func() {
		if c.leave() {
			c.slot.mu.Lock()
			defer c.slot.mu.Unlock()
			c.slot.wire.end(ErrClosed) // the newest: this client's may have ended before
		}
	})
	return nil
}

// Done is closed when the connection ends; Err says why.
func (c *Client) Done() <-chan struct{} { return c.w.done }

func (c *Client) Err() error {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	return c.w.err
}

// Entity is the logical address of what answers at the vehicle's address: usually its gateway.
func (c *Client) Entity() uint16 { return c.w.entity }

// wire is the connection itself.
type wire struct {
	nc      net.Conn
	version byte
	tester  uint16
	entity  uint16

	writing sync.Mutex
	said    time.Time // guarded by writing

	mu    sync.Mutex
	err   error
	done  chan struct{}
	links map[*Link]struct{}
}

// activations are the answers to a routing activation that say no.
var activations = map[byte]string{
	0x00: "it does not know the gateway's address as a tester's (%04X): set the one the vehicle's maker gives",
	0x01: "it has as many testers as it takes: end another one's connection",
	0x02: "it knows this connection by another tester address than %04X",
	0x03: "another tester has the address %04X: give the gateway another one",
	0x04: "it wants to be authenticated first, the way its maker gives",
	0x05: "somebody at the vehicle refused it",
	0x06: "it does not know this kind of routing activation",
	0x07: "it takes only encrypted connections (TLS)",
	0x11: "somebody at the vehicle has to allow it first",
}

func dial(ctx context.Context, e *Endpoint, version byte) (*wire, error) {
	ctx, stop := context.WithTimeout(ctx, dialTimeout)
	defer stop()
	nc, err := (&net.Dialer{Control: endWhenUnheard, KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: goneAfter, Interval: goneAfter / 3, Count: 3}}).
		DialContext(ctx, "tcp", e.Address())
	if err != nil {
		return nil, fmt.Errorf("connecting to the vehicle at %s: %w", e.Address(), err)
	}
	nc = drv.LineDialer(ctx).Hold(nc.(*net.TCPConn))
	if e.tls != nil {
		tc := tls.Client(nc, e.tls)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = nc.Close()
			return nil, fmt.Errorf("the encrypted connection to the vehicle at %s: %w", e.Address(), err)
		}
		nc = tc
	}
	w := &wire{nc: nc, version: version, tester: e.tester, done: make(chan struct{}), links: map[*Link]struct{}{}}
	until, _ := ctx.Deadline()
	_ = nc.SetDeadline(until)
	undo := context.AfterFunc(ctx, func() { _ = nc.SetDeadline(time.Now()) })
	err = w.activate(byte(e.Activation))
	if !undo() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = nc.Close()
		return nil, fmt.Errorf("the vehicle at %s: %w", e.Address(), err)
	}
	_ = nc.SetDeadline(time.Time{})
	go w.read()
	go w.keep()
	return w, nil
}

// activate has the vehicle route this tester's diagnostics.
func (w *wire) activate(kind byte) error {
	if err := w.write(msgActivate, two(w.tester), []byte{kind, 0, 0, 0, 0}); err != nil {
		return err
	}
	for {
		_, what, b, err := receive(w.nc, MaxMessage)
		var slow net.Error
		switch {
		case errors.As(err, &slow) && slow.Timeout():
			return errors.New("it does not answer the routing activation")
		case err != nil:
			return fmt.Errorf("it ended the connection before it answered the routing activation: %w", err)
		case what == msgRefused && len(b) > 0 && b[0] == badPattern:
			return errPattern
		case what == msgRefused:
			return errors.New("it does not take a routing activation")
		case what == msgAlive:
			if err := w.write(msgAliveYes, two(w.tester)); err != nil {
				return err
			}
		case what == msgActivated && len(b) >= 5:
			w.entity = binary.BigEndian.Uint16(b[2:])
			if b[4] == 0x10 {
				return nil
			}
			why := cmp.Or(activations[b[4]], fmt.Sprintf("its reason is %02X, which its maker explains", b[4]))
			if strings.Contains(why, "%") {
				why = fmt.Sprintf(why, w.tester)
			}
			return fmt.Errorf("it refused the routing activation: %s", why)
		}
	}
}

func (w *wire) write(kind uint16, parts ...[]byte) error {
	w.writing.Lock()
	defer w.writing.Unlock()
	w.said = time.Now()
	_ = w.nc.SetWriteDeadline(time.Now().Add(takeTimeout))
	_, err := w.nc.Write(message(w.version, kind, parts...))
	return err
}

func (w *wire) ended() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *wire) end(why error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = why
		close(w.done)
		_ = w.nc.Close()
	}
}

// keep says that the tester is still there, on a connection nobody asks anything on.
func (w *wire) keep() {
	t := time.NewTicker(idleAfter / 4)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-t.C:
		}
		w.writing.Lock()
		quiet := time.Since(w.said) >= idleAfter
		w.writing.Unlock()
		if quiet {
			if err := w.write(msgAliveYes, two(w.tester)); err != nil {
				w.end(fmt.Errorf("the vehicle is not reached any more: %w", err))
			}
		}
	}
}

func (w *wire) read() {
	for {
		_, kind, b, err := receive(w.nc, MaxMessage)
		if errors.Is(err, errSize) {
			continue
		}
		if err != nil {
			w.end(fmt.Errorf("the vehicle ended the connection: %w", err))
			return
		}
		switch {
		case kind == msgAlive:
			go func() { _ = w.write(msgAliveYes, two(w.tester)) }()
		case kind == msgRefused && len(b) > 0:
			w.each(func(l *Link) { l.took(headerRefused | int(b[0])) })
		case (kind == msgTaken || kind == msgNotTaken) && len(b) >= 5:
			from, code := binary.BigEndian.Uint16(b), int(b[4])
			if kind == msgTaken {
				code = 0
			}
			w.each(func(l *Link) {
				if l.target == from {
					l.took(code)
				}
			})
		case kind == msgDiagnostic && len(b) > 4:
			from := binary.BigEndian.Uint16(b)
			w.each(func(l *Link) {
				if l.target == from || l.target == Everybody {
					l.took(0) // who answers has taken it
					l.put(Answer{From: from, Data: b[4:]})
				}
			})
		}
	}
}

func (w *wire) each(do func(*Link)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for l := range w.links {
		do(l)
	}
}

// Answer is what a control unit said.
type Answer struct {
	From uint16
	Data []byte
}

// Link is the way to one control unit, by its logical address; or to Everybody, whose answers Next tells apart.
type Link struct {
	w       *wire
	target  uint16
	taken   chan int
	answers chan Answer
	closed  chan struct{}
	once    sync.Once
}

// Link opens the way to a control unit.
func (c *Client) Link(target uint16) *Link {
	l := &Link{w: c.w, target: target, taken: make(chan int, 1), answers: make(chan Answer, queued), closed: make(chan struct{})}
	c.w.mu.Lock()
	c.w.links[l] = struct{}{}
	c.w.mu.Unlock()
	return l
}

func (l *Link) Close() error {
	l.once.Do(func() {
		l.w.mu.Lock()
		delete(l.w.links, l)
		l.w.mu.Unlock()
		close(l.closed)
	})
	return nil
}

func (l *Link) took(code int) {
	select {
	case l.taken <- code:
	default:
	}
}

func (l *Link) put(a Answer) {
	for {
		select {
		case l.answers <- a:
			return
		default:
		}
		select {
		case <-l.answers:
		default:
		}
	}
}

// Send asks, and returns when the vehicle took the question to its control unit.
func (l *Link) Send(ctx context.Context, data []byte) error {
	select {
	case <-l.taken:
	default:
	}
	if err := l.w.write(msgDiagnostic, two(l.w.tester), two(l.target), data); err != nil {
		if l.w.ended() {
			return l.over()
		}
		l.w.end(fmt.Errorf("the vehicle is not reached any more: %w", err))
		return err
	}
	t := time.NewTimer(takeTimeout)
	defer t.Stop()
	select {
	case code := <-l.taken:
		switch {
		case code == 0:
			return nil
		case code == badTarget || code == badUnreached:
			return ErrNoUnit
		case code == badSource:
			return fmt.Errorf("the vehicle does not take messages from the tester address %04X", l.w.tester)
		case code == badTooLarge || code == headerRefused|badSize:
			return errors.New("the message is longer than the vehicle takes")
		}
		return fmt.Errorf("the vehicle did not take the message (reason %02X)", code&0xFF)
	case <-t.C:
		return ErrTimeout
	case <-ctx.Done():
		return ctx.Err()
	case <-l.w.done:
		return l.over()
	case <-l.closed:
		return ErrClosed
	}
}

func (l *Link) over() error {
	l.w.mu.Lock()
	defer l.w.mu.Unlock()
	return l.w.err
}

// Next is the next answer; one that is there is given even when ctx has ended.
func (l *Link) Next(ctx context.Context) (Answer, error) {
	select {
	case a := <-l.answers:
		return a, nil
	default:
	}
	select {
	case a := <-l.answers:
		return a, nil
	case <-ctx.Done():
		return Answer{}, ctx.Err()
	case <-l.w.done:
		return Answer{}, l.over()
	case <-l.closed:
		return Answer{}, ErrClosed
	}
}

// Receive is Next's data.
func (l *Link) Receive(ctx context.Context) ([]byte, error) {
	a, err := l.Next(ctx)
	return a.Data, err
}

// Vehicle is what a vehicle, or a machine, says of itself to who asks the network.
type Vehicle struct {
	Host   string
	Entity uint16
	// VIN is its number ("" when it does not know it yet).
	VIN string
	EID [6]byte
}

// Find asks the gateway's networks which vehicles are there, and listens for as long as wait.
func Find(ctx context.Context, wait time.Duration) ([]Vehicle, error) {
	return find(ctx, wait, broadcasts())
}

func find(ctx context.Context, wait time.Duration, to []*net.UDPAddr) ([]Vehicle, error) {
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer pc.Close()
	defer context.AfterFunc(ctx, func() { _ = pc.SetReadDeadline(time.Now()) })()
	_ = pc.SetReadDeadline(time.Now().Add(wait))
	for _, a := range to {
		_, _ = pc.WriteToUDP(message(versionAny, msgIdentify), a) // a network that is down has none
	}
	var out []Vehicle
	b := make([]byte, 2048)
	for {
		n, from, err := pc.ReadFromUDP(b)
		if err != nil {
			return out, ctx.Err()
		}
		if v, ok := vehicleOf(b[:n]); ok {
			v.Host = from.IP.String()
			if !slices.ContainsFunc(out, func(o Vehicle) bool { return o.Host == v.Host && o.Entity == v.Entity }) {
				out = append(out, v)
			}
		}
	}
}

func vehicleOf(b []byte) (Vehicle, bool) {
	if len(b) < 8+32 {
		return Vehicle{}, false
	}
	kind, n, err := header(b)
	if err != nil || kind != msgVehicle || int(n) != len(b)-8 {
		return Vehicle{}, false
	}
	p := b[8:]
	v := Vehicle{Entity: binary.BigEndian.Uint16(p[17:])}
	copy(v.EID[:], p[19:])
	if !slices.ContainsFunc(p[:17], func(c byte) bool { return c < ' ' || c > '~' }) {
		v.VIN = strings.TrimSpace(string(p[:17]))
	}
	return v, true
}

// broadcasts are the broadcast addresses of the networks this computer is on.
func broadcasts() []*net.UDPAddr {
	out := []*net.UDPAddr{{IP: net.IPv4bcast, Port: Port}}
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			ip, mask := n.IP.To4(), net.IP(n.Mask).To4()
			if mask == nil {
				continue
			}
			all := make(net.IP, 4)
			for k := range all {
				all[k] = ip[k] | ^mask[k]
			}
			out = append(out, &net.UDPAddr{IP: all, Port: Port})
		}
	}
	return out
}
