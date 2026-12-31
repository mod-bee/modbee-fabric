// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-serial"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Config is a serial text connection's config bag (edge-contract FIELD_PROTOCOLS 'serial').
type Config struct {
	Transport  string `json:"transport"` // serial | tcp | udp | tcp-listen
	SerialPort string `json:"serialPort"`
	BaudRate   int    `json:"baudRate"`
	DataBits   int    `json:"dataBits"`
	Parity     string `json:"parity"`
	StopBits   int    `json:"stopBits"`
	Lines
	DTROnOpen        string `json:"dtrOnOpen"` // keep | on | off
	RTSOnOpen        string `json:"rtsOnOpen"` // keep | on | off
	CustomBaudRate   int    `json:"customBaudRate"`
	VerifySettings   bool   `json:"verifySettings"`
	UncheckedAddress bool   `json:"uncheckedAddress"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	ListenPort       int    `json:"listenPort"`  // udp, tcp-listen: the gateway's port
	BindAddress      string `json:"bindAddress"` // udp, tcp-listen: the gateway's address taken ("" = every one)
	OnlyFrom         string `json:"onlyFrom"`    // udp: the one sender taken, host or host:port ("" = anyone)
	SendTo           string `json:"sendTo"`      // udp: where a send goes, host:port ("" = the last sender)
	Terminator       string `json:"terminator"`  // crlf | lf | cr | etx | custom | fixed
	CustomTerminator string `json:"customTerminator"`
	FixedLength      int    `json:"fixedLength"`
	StartByte        string `json:"startByte"`
	Encoding         string `json:"encoding"` // ascii | latin1 | utf8
	Mode             string `json:"mode"`     // listen | poll
	Separator        string `json:"separator"`
	StaleMs          int    `json:"staleMs"`
	TimeoutMs        int    `json:"timeoutMs"`
	PingRequest      string `json:"pingRequest"`
}

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// settings is a checked config: the framer, encoding and times a connection runs on.
type settings struct {
	Config
	enc     encoding
	sep     string
	listen  bool
	timeout time.Duration
	stale   time.Duration
	term    []byte
	start   []byte
	trim    string
}

func (c Config) check() (*settings, error) {
	s := &settings{Config: c, sep: ",", listen: c.Mode != "poll"}
	if c.Mode != "" && c.Mode != "listen" && c.Mode != "poll" {
		return nil, fmt.Errorf("mode %q: listen (the device sends on its own) or poll (the device is asked)", c.Mode)
	}
	var err error
	if s.enc, err = encodingOf(c.Encoding); err != nil {
		return nil, err
	}
	if c.Separator != "" {
		b, err := unescape(c.Separator, encUTF8)
		if err != nil {
			return nil, fmt.Errorf("field separator: %w", err)
		}
		s.sep = string(b)
	}
	s.timeout = time.Duration(nonZero(c.TimeoutMs, 3000)) * time.Millisecond
	s.stale = time.Duration(nonZero(c.StaleMs, 10000)) * time.Millisecond
	switch c.Transport {
	case "tcp":
		if strings.TrimSpace(c.Host) == "" {
			return nil, errors.New("the device's host is not set")
		}
		if c.Port < 0 || c.Port > 65535 || c.Port == 0 {
			return nil, errors.New("the device's TCP port is not set")
		}
	case "udp", "tcp-listen":
		if c.ListenPort < 1 || c.ListenPort > 65535 {
			return nil, errors.New("the local port the device reaches is not set")
		}
	case "", "serial":
		if err := c.checkPort(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("line %q: serial, tcp, udp or tcp-listen", c.Transport)
	}
	switch c.Terminator {
	case "", "crlf":
		s.term = []byte("\r\n")
	case "lf":
		s.term, s.trim = []byte("\n"), "lf"
	case "cr":
		s.term, s.trim = []byte("\r"), "cr"
	case "etx":
		s.term = []byte{0x03}
	case "custom":
		if s.term, err = hexBytes(c.CustomTerminator); err != nil {
			return nil, fmt.Errorf("custom terminator: %w", err)
		}
	case "fixed":
		if c.FixedLength < 1 || c.FixedLength > maxMessage {
			return nil, fmt.Errorf("fixed message length: 1 to %d bytes", maxMessage)
		}
	default:
		return nil, fmt.Errorf("terminator %q: crlf, lf, cr, etx, custom or fixed", c.Terminator)
	}
	if strings.TrimSpace(c.StartByte) != "" {
		if s.start, err = hexBytes(c.StartByte); err != nil || len(s.start) != 1 {
			return nil, fmt.Errorf("start byte %q: one byte as two hex digits, like 02", c.StartByte)
		}
	}
	return s, nil
}

func (s *settings) framer() *framer {
	f := &framer{term: s.term, start: s.start, trim: s.trim}
	if s.Terminator == "fixed" {
		f.fixed = s.FixedLength
	}
	return f
}

func (s *settings) where() string {
	switch s.Transport {
	case "tcp":
		return fmt.Sprintf("%s:%d", s.Host, s.Port)
	case "udp":
		return "UDP " + s.listenAddr()
	case "tcp-listen":
		return "TCP " + s.listenAddr() + " (the device connects)"
	}
	return s.SerialPort
}

// Protocol is the `serial` connection type.
type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "serial", Label: "Serial / text device", Operations: []string{"read", "write", "subscribe", "test"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	if _, err := check(it); err != nil {
		return "", err
	}
	return it.GetAddress(), nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	s, err := c.check()
	if err != nil {
		return nil, err
	}
	rw, err := openLine(ctx, s)
	if err != nil {
		return nil, err
	}
	cn := newConn(rw, s)
	if err := cn.setLinesOnOpen(); err != nil {
		_ = cn.Close()
		return nil, err
	}
	return cn, nil
}

func openLine(ctx context.Context, s *settings) (io.ReadWriteCloser, error) {
	switch s.Transport {
	case "udp":
		return openUDP(s)
	case "tcp-listen":
		return openTCPListen(s)
	}
	if s.Transport == "tcp" {
		dctx, done := context.WithTimeout(ctx, s.timeout)
		defer done()
		c, err := drv.LineDialer(ctx).DialContext(dctx, "tcp", s.where())
		if err != nil {
			return nil, fmt.Errorf("cannot connect to %s: %w", s.where(), err)
		}
		return c, nil
	}
	return openPort(s)
}

// ---- the connection --------------------------------------------------------------------------------------------------

type message struct {
	text string
	at   time.Time
	n    int // its place among the messages since the line opened, from 1
}

const ringSize = 64

type sentValue struct {
	text string
	at   time.Time
}

type conn struct {
	s  *settings
	rw io.ReadWriteCloser
	fr *framer

	req     sync.Mutex // one request at a time on the line
	replies chan message
	opened  time.Time

	mu     sync.Mutex // everything below
	ring   []message  // the latest messages, newest last (seeds a tag the reader has not seen before)
	latest map[string]*message
	whens  map[string]*regexp.Regexp
	sent   map[uint32]sentValue
	output map[string]sentValue // a modem output's last state ("1" or "0"), by line
	count  int
	lastMs int64 // the millisecond the latest message is dated
	err    error
	closed bool

	listeners map[int]func(message) // the scan subscriptions, each told every message as it arrives
	nextKey   int

	failed chan error

	lines serial.ModemLines // the port's modem lines (nil on a TCP line)
}

func newConn(rw io.ReadWriteCloser, s *settings) *conn {
	c := &conn{
		s: s, rw: rw, fr: s.framer(), replies: make(chan message, 64), opened: time.Now(),
		latest: map[string]*message{}, whens: map[string]*regexp.Regexp{}, sent: map[uint32]sentValue{}, output: map[string]sentValue{}, failed: make(chan error, 1),
		listeners: map[int]func(message){},
	}
	if m, ok := rw.(interface{ modemLines() serial.ModemLines }); ok {
		c.lines = m.modemLines()
	}
	go c.reader()
	return c
}

func (c *conn) reader() {
	_, whole := c.rw.(datagramLine)
	size := 1024
	if whole {
		size = 65536 // a datagram is read whole or not at all
	}
	buf := make([]byte, size)
	for {
		n, err := c.rw.Read(buf)
		if n > 0 {
			msgs := c.fr.feed(buf[:n])
			if whole { // a datagram ends its last message
				msgs = append(msgs, c.fr.flush()...)
			}
			for _, m := range msgs {
				c.deliver(message{text: decode(m, c.s.enc), at: time.Now()})
			}
		}
		if errors.Is(err, errNewPeer) {
			c.fr.reset()
			continue
		}
		if err != nil {
			c.mu.Lock()
			if !c.closed {
				why := fmt.Errorf("the connection to %s ended: %w", c.s.where(), err)
				if errors.Is(err, io.EOF) {
					why = fmt.Errorf("the device at %s closed the connection", c.s.where())
				}
				c.err = why
				select {
				case c.failed <- why:
				default:
				}
			}
			c.mu.Unlock()
			return
		}
	}
}

// deliver is called by the reader alone, so each listener hears the messages in the order they came. Each message is
// dated a millisecond after the one before at the least (two read in one chunk would share one): history keeps one
// sample per tag and millisecond, and each scan is its own.
func (c *conn) deliver(m message) {
	c.mu.Lock()
	c.count++
	m.n = c.count
	if m.at.UnixMilli() <= c.lastMs {
		m.at = time.UnixMilli(c.lastMs + 1)
	}
	c.lastMs = m.at.UnixMilli()
	if len(c.ring) == ringSize {
		c.ring = c.ring[1:]
	}
	c.ring = append(c.ring, m)
	for w, re := range c.whens {
		if re == nil || re.MatchString(m.text) {
			mm := m
			c.latest[w] = &mm
		}
	}
	hear := make([]func(message), 0, len(c.listeners))
	for _, l := range c.listeners {
		hear = append(hear, l)
	}
	c.mu.Unlock()
	for _, l := range hear {
		l(m)
	}
	select {
	case c.replies <- m:
	default: // nobody is waiting for replies and the buffer is full: the oldest matter least
		select {
		case <-c.replies:
		default:
		}
		select {
		case c.replies <- m:
		default:
		}
	}
}

func (c *conn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.rw.Close()
}

// Failed yields once, with why, when the line has ended (the device hung up, the adapter was unplugged).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) lineErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *conn) drain() {
	for {
		select {
		case <-c.replies:
		default:
			return
		}
	}
}

func (c *conn) send(b []byte) error {
	if d, ok := c.rw.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = d.SetWriteDeadline(time.Now().Add(c.s.timeout))
	}
	if _, err := c.rw.Write(b); err != nil {
		return fmt.Errorf("cannot send to %s: %w", c.s.where(), err)
	}
	return nil
}

// next waits for a message the accept function likes (nil = any) for up to the timeout.
func (c *conn) next(ctx context.Context, accept func(string) bool) (message, bool, error) {
	t := time.NewTimer(c.s.timeout)
	defer t.Stop()
	for {
		select {
		case m := <-c.replies:
			if accept == nil || accept(m.text) {
				return m, true, nil
			}
		case <-t.C:
			return message{}, false, nil
		case err := <-c.failed:
			c.failed <- err // keep it for the host's watcher
			return message{}, false, err
		case <-ctx.Done():
			return message{}, false, ctx.Err()
		}
	}
}

func (c *conn) ask(ctx context.Context, request []byte) (message, bool, error) {
	c.req.Lock()
	defer c.req.Unlock()
	c.drain()
	if len(request) > 0 {
		if err := c.send(request); err != nil {
			return message{}, false, err
		}
	}
	return c.next(ctx, nil)
}

// Identity: the first sign of life — a reply to the health-check request (poll), or any message (listen).
func (c *conn) Identity(ctx context.Context) (string, error) {
	if !c.s.listen && c.s.PingRequest == "" {
		return drv.Identified(ctx, drv.Say("Text device at {where} (polling): the line is open (set a health-check request to also check that it answers)", "where", c.s.where())), nil
	}
	if c.s.listen {
		c.req.Lock()
		defer c.req.Unlock()
		c.drain()
	}
	var m message
	var ok bool
	var err error
	if c.s.listen {
		m, ok, err = c.next(ctx, nil)
	} else {
		var b []byte
		if b, err = unescape(c.s.PingRequest, c.s.enc); err == nil {
			m, ok, err = c.ask(ctx, b)
		}
	}
	if err != nil {
		return "", err
	}
	if !ok {
		if c.s.listen {
			return "", fmt.Errorf("the device at %s sent nothing within %d ms (is it set to send on its own, and is the baud rate right?)", c.s.where(), c.s.timeout.Milliseconds())
		}
		return "", fmt.Errorf("the device at %s did not answer %q within %d ms (is the baud rate right?)", c.s.where(), c.s.PingRequest, c.s.timeout.Milliseconds())
	}
	if c.s.listen {
		return drv.Identified(ctx, drv.Say("Text device at {where} (listening) sent {text}", "where", c.s.where(), "text", strconv.Quote(clip(m.text)))), nil
	}
	return drv.Identified(ctx, drv.Say("Text device at {where} (polling) sent {text}", "where", c.s.where(), "text", strconv.Quote(clip(m.text)))), nil
}

func clip(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

// ---- read ------------------------------------------------------------------------------------------------------------

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	pts := make([]*point, len(items))
	now := time.Now()
	for i, it := range items {
		p, err := check(it)
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now.UnixMilli())
			continue
		}
		pts[i] = p
		if p.send {
			out[i] = c.sentValue(it, p)
		}
	}
	c.readModem(items, pts, out)
	if err := c.lineErr(); err != nil {
		return nil, err
	}
	if c.s.listen {
		return out, c.readListen(items, pts, out)
	}
	return out, c.readPoll(ctx, items, pts, out)
}

// value turns a message into a point's value.
func (c *conn) value(it *pb.Item, p *point, m message) *pb.Value {
	id := it.GetItemId()
	if p.whenRe != nil && !p.whenRe.MatchString(m.text) {
		return drv.Bad(id, drv.QualityBad, m.at.UnixMilli())
	}
	txt, err := p.extract(m.text, c.s.sep)
	if err == nil {
		var v any
		if v, err = convert(txt, it.GetWireType()); err == nil {
			return drv.ToValue(id, v, m.at.UnixMilli())
		}
	}
	return drv.Bad(id, drv.QualityBad, m.at.UnixMilli())
}

// watch keeps the latest message of the point's filter from now on; at first sight of a filter it starts from the
// recent messages. Called with c.mu held.
func (c *conn) watch(p *point) {
	if _, seen := c.whens[p.when]; seen {
		return
	}
	c.whens[p.when] = p.whenRe
	for j := len(c.ring) - 1; j >= 0; j-- {
		if p.whenRe == nil || p.whenRe.MatchString(c.ring[j].text) {
			m := c.ring[j]
			c.latest[p.when] = &m
			return
		}
	}
}

func (c *conn) readListen(items []*pb.Item, pts []*point, out []*pb.Value) error {
	now := time.Now()
	c.mu.Lock()
	for i, p := range pts {
		if p == nil || !p.onLine() {
			continue
		}
		if p.ask != "" {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now.UnixMilli()) // a listening line is not asked
			continue
		}
		c.watch(p)
	}
	latest := map[string]*message{}
	for k, v := range c.latest {
		latest[k] = v
	}
	count := c.count
	c.mu.Unlock()
	listening := 0
	for i, p := range pts {
		if p == nil || !p.onLine() || p.ask != "" {
			continue
		}
		m := latest[p.when]
		if !p.scan {
			listening++ // a reader silent all day is normal: a scan point neither goes stale nor fails the line
		}
		switch {
		case m == nil:
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now.UnixMilli())
		case p.scan:
			out[i] = scanValue(items[i].GetItemId(), *m)
		case now.Sub(m.at) > c.s.stale:
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityStale, m.at.UnixMilli())
		default:
			out[i] = c.value(items[i], p, *m)
		}
	}
	if listening > 0 && count == 0 && now.Sub(c.opened) > max(c.s.stale, c.s.timeout) {
		return fmt.Errorf("the device at %s has sent nothing in %d s (is it set to send on its own, and is the baud rate right?)", c.s.where(), int(now.Sub(c.opened).Seconds()))
	}
	return nil
}

func (c *conn) readPoll(ctx context.Context, items []*pb.Item, pts []*point, out []*pb.Value) error {
	groups := map[string][]int{}
	var order []string
	for i, p := range pts {
		if p == nil || !p.onLine() {
			continue
		}
		if p.scan { // a polling line's messages are replies to its requests, not codes a reader sends
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		k := p.askKey()
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	silent := 0
	for _, k := range order {
		req, err := unescape(k, c.s.enc)
		if err != nil { // the request cannot be sent in this encoding: those points are bad, the line is fine
			for _, i := range groups[k] {
				out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			}
			continue
		}
		m, ok, err := c.ask(ctx, req)
		if err != nil && !errors.Is(err, errNoDevice) {
			return err
		}
		if err != nil { // no device to ask yet (it comes to the gateway): those points are bad, the line is fine
			for _, i := range groups[k] {
				out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			}
			continue
		}
		if !ok {
			silent++
			for _, i := range groups[k] {
				out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			}
			continue
		}
		for _, i := range groups[k] {
			out[i] = c.value(items[i], pts[i], m)
		}
	}
	if len(order) > 0 && silent == len(order) {
		return fmt.Errorf("the device at %s did not answer within %d ms (asked %s; is the baud rate right?)", c.s.where(), c.s.timeout.Milliseconds(), quotedAsks(order))
	}
	return nil
}

func quotedAsks(order []string) string {
	q := make([]string, 0, len(order))
	for _, k := range order {
		if k == "" {
			k = "(nothing)"
		}
		q = append(q, strconv.Quote(k))
		if len(q) == 3 {
			break
		}
	}
	return strings.Join(q, ", ")
}

// sentValue is what a send tag reads: the last value written, else its init text, else nothing yet.
func (c *conn) sentValue(it *pb.Item, p *point) *pb.Value {
	id := it.GetItemId()
	c.mu.Lock()
	s, ok := c.sent[id]
	c.mu.Unlock()
	if !ok {
		if !p.hasInt {
			return drv.Bad(id, drv.QualityBad, time.Now().UnixMilli())
		}
		s = sentValue{p.init, c.opened}
	}
	v, err := convert(s.text, it.GetWireType())
	if err != nil {
		return drv.Bad(id, drv.QualityBad, s.at.UnixMilli())
	}
	return drv.ToValue(id, v, s.at.UnixMilli())
}

// ---- write -----------------------------------------------------------------------------------------------------------

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		fail, err := c.writeOne(ctx, w)
		switch {
		case fail != nil:
			return nil, fail // the line failed
		case err != nil:
			st.Error = err.Error()
		default:
			st.Ok = true
		}
	}
	return out, nil
}

// writeOne returns (lineError, refusal): a refusal is the write's own, a line error fails the connection.
func (c *conn) writeOne(ctx context.Context, w *pb.WriteItem) (error, error) {
	it := w.GetItem()
	p, err := check(it)
	if err != nil {
		return nil, err
	}
	if p.modem != "" {
		return nil, c.writeModem(p, w.GetValue())
	}
	if !p.send {
		return nil, errors.New("this point is read only; a writable point's address starts with send: (send:SP {value}\\r)")
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return nil, err
	}
	if f, ok := v.([]any); ok {
		return nil, fmt.Errorf("%v: a single value is written, not a list", f)
	}
	txt, err := valueText(v)
	if err != nil {
		return nil, err
	}
	var frame []byte
	for i, part := range strings.Split(p.tpl, "{value}") {
		if i > 0 {
			b, err := encodeText(txt, c.s.enc)
			if err != nil {
				return nil, err
			}
			frame = append(frame, b...)
		}
		b, err := unescape(part, c.s.enc)
		if err != nil {
			return nil, err
		}
		frame = append(frame, b...)
	}
	c.req.Lock()
	defer c.req.Unlock()
	c.drain()
	if err := c.send(frame); err != nil {
		if errors.Is(err, errNoDevice) {
			return nil, err
		}
		return err, nil
	}
	if p.expect != nil {
		m, ok, err := c.next(ctx, p.expect.MatchString)
		if err != nil {
			return err, nil
		}
		if !ok {
			return nil, fmt.Errorf("the device did not acknowledge within %d ms (expected a reply matching %s)", c.s.timeout.Milliseconds(), p.expect)
		}
		_ = m
	}
	c.mu.Lock()
	c.sent[it.GetItemId()] = sentValue{txt, time.Now()}
	c.mu.Unlock()
	return nil, nil
}
