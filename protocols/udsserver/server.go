// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package udsserver is the gateway as a control unit on a CAN bus or over Ethernet (DoIP) (northbound): a workshop's tester, or a scan tool,
// reads the gateway's tags as data identifiers and as the live data every vehicle has, by the map an administrator keeps
// in core; sees faults while their tags are true, and the ones that were until it clears them; and writes the tags it may
// write through core's one write path. A record with a tag that is not good is refused as not available now.
package udsserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/doip"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/uds"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

const (
	// longest is the longest question it takes and answer it gives: what a CAN bus carries.
	longest = 4095
	// answerWithin is how long a tester waits without a word; after it, it is told that the answer comes later.
	answerWithin = 40 * time.Millisecond
	againWithin  = 2 * time.Second
	// sessionEnds is how long a session lasts when nobody says that somebody is there.
	sessionEnds = 5 * time.Second
	// writeTimeout is how long core has for a write.
	writeTimeout = 10 * time.Second

	// The bits of a fault's status: failed now and in this round; and in one before, stored.
	active = 0x2F
	stored = 0x28
)

func good(q int) bool { return q == 192 || q == 2 }

// Writer is core's one write path.
type Writer interface {
	WriteTag(ctx context.Context, tagID string, value any, client string) error
}

// Status is how the control unit is doing, as it posts it to core: the shared counts, and its own.
type Status struct {
	northbound.Status
	Bus    string `json:"bus"`
	BusUp  bool   `json:"busUp"`
	Unit   string `json:"unit"`
	Faults int    `json:"faults"`
}

// Server is the control unit, made from the config and the live values it is given.
type Server struct {
	w   Writer
	log func(format string, a ...any)
	st  *northbound.Stats
	pki string // the folder of its certificate, for encrypted connections

	answered atomic.Int64

	mu      sync.Mutex
	stale   bool
	cfg     *compiled
	version int
	values  map[string]northbound.Value
	was     map[[3]byte]bool // faults that were there since they were cleared last
	on      way              // nil: on nothing
	busCfg  string
	stop    context.CancelFunc
	done    chan struct{}

	// Wrong keys count whoever tried them, so that a tester that connects again has no more tries than one that stays.
	wrong int
	until time.Time // no key is taken before

	open   func(context.Context, canlink.Link, string) (canbus.Transport, error)
	up     func(canlink.Link) error
	manage func(canlink.Link, string, can.Managed) error
}

// way is what the control unit is on: a CAN bus, or the network.
type way interface {
	Done() <-chan struct{}
	Close() error
}

// New returns a control unit that writes through w and logs with logf; pki is the folder of its certificate.
func New(w Writer, pki string, logf func(string, ...any)) *Server {
	return &Server{w: w, pki: pki, log: logf, st: northbound.NewStats(), values: map[string]northbound.Value{}, was: map[[3]byte]bool{}, manage: can.ManageInterface,
		open: func(ctx context.Context, l canlink.Link, frames string) (canbus.Transport, error) {
			return canlink.Open(ctx, l, frames, false)
		},
		up: func(l canlink.Link) error {
			if l.SocketCAN() {
				return canlink.InterfaceUp(l.Interface)
			}
			return nil
		}}
}

// Run is the control unit as the agent runs it (modbee-drivers --server uds), against core's internal API
// (/api/v1/uds-server/internal).
func Run(ctx context.Context, c *northbound.Core, version, pki string, logf func(string, ...any)) error {
	s := New(c, pki, logf)
	logf("ModBee UDS control unit %s starting", version)
	northbound.RunBus(ctx, c, s, func(c Config) int { return len(c.Points) }, func() any { return s.Status() }, logf)
	return nil
}

// Version is the config's version the control unit serves.
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Fail keeps an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.st.Fail(msg) {
		s.log("%s", msg)
	}
}

// Status is what the control unit reports to core.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Status: s.st.View(), BusUp: s.on != nil}
	if s.cfg != nil {
		st.Bus, st.Unit = s.cfg.cfg.where(), s.cfg.unit.String()
		for _, id := range s.cfg.order {
			if s.failing(id) {
				st.Faults++
			}
		}
	}
	return st
}

func (c *compiled) busKey() string {
	if c.cfg.ethernet() {
		return fmt.Sprintf("%+v/%s", c.cfg.Ethernet, c.unit)
	}
	return fmt.Sprintf("%+v/%+v/%s/%v/%s", c.cfg.Link, c.cfg.Managed, c.cfg.Frames, c.cfg.BRS, c.unit)
}

// SetConfig takes a config. A changed bus or identifier joins the bus again; a changed map does not.
func (s *Server) SetConfig(cfg Config) error {
	c, err := cfg.compile()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg, s.version = c, cfg.Version
	for id := range s.was {
		if c.faults[id] == nil {
			delete(s.was, id)
		}
	}
	s.remember()
	again := s.on != nil && s.busCfg != c.busKey()
	s.mu.Unlock()
	if !again {
		return nil
	}
	s.log("joining the bus again: its settings changed")
	s.Stop()
	return s.Start()
}

// Start opens the bus, or the port, and answers there.
func (s *Server) Start() error {
	s.mu.Lock()
	c := s.cfg
	s.mu.Unlock()
	if c.cfg.ethernet() {
		return s.listen(c)
	}
	link, frames := c.cfg.Link, c.cfg.Frames
	if err := s.manage(link, frames, c.cfg.Managed); err != nil {
		return err
	}
	if err := s.up(link); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t, err := s.open(ctx, link, frames)
	if err != nil {
		return err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(link.Where()))
	if err != nil {
		_ = t.Close()
		return err
	}
	tp, err := isotp.Dial(b, isotp.Config{TxID: canbus.ID(c.unit.From), RxID: canbus.ID(c.unit.To), ExtendedIDs: c.unit.Extended,
		Padding: true, FD: frames == "fd", BRS: c.cfg.BRS, MaxMessageSize: longest})
	if err != nil {
		_ = b.Close()
		return err
	}
	common, err := b.Subscribe(canbus.WithoutEcho(), canbus.WithQueueSize(64))
	if err != nil {
		_ = b.Close()
		return err
	}
	run, stop := context.WithCancel(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on, s.busCfg, s.stop, s.done = b, c.busKey(), stop, make(chan struct{})
	go s.serve(run, s.done, tp, common, c.unit)
	return nil
}

// listen answers testers over the network, each by itself.
func (s *Server) listen(c *compiled) error {
	e := c.cfg.Ethernet
	cfg := doip.ServerConfig{Port: e.Port, Unit: uint16(c.unit.To), VIN: e.VIN, Testers: e.Testers, MaxMessage: longest + 4,
		Allow:  func(a netip.Addr) bool { return northbound.Allowed(e.Allow, a) },
		Joined: func(t *doip.Tester) { s.st.Join(t.String(), t.String()) },
		Left:   func(t *doip.Tester) { s.st.Leave(t.String()) },
		Refused: func(who, why string) {
			s.st.Refuse()
			s.Fail("refused %s: %s", who, why)
		},
		Serve: func(ctx context.Context, from *doip.Tester) {
			t := &tester{session: 1, who: from.String(), name: fmt.Sprintf("tester %s on %s", from, c.unit)}
			for {
				q, err := from.Receive(ctx)
				if err != nil {
					return
				}
				if len(q.Data) > 0 {
					s.reply(ctx, from, t, question{q.Data, q.Everybody})
				}
			}
		},
	}
	if e.Encrypted {
		if s.pki == "" {
			return errors.New("there is no folder for the certificate that encrypted connections need")
		}
		own, err := northbound.OwnCertificate(s.pki, 0)
		if err != nil {
			return fmt.Errorf("the gateway's certificate: %w", err)
		}
		cfg.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{own}}
	}
	d, err := doip.Listen(cfg)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	close(done) // Close waits for its testers
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on, s.busCfg, s.stop, s.done = d, c.busKey(), func() {}, done
	return nil
}

// Stop leaves the bus, or the network.
func (s *Server) Stop() {
	s.mu.Lock()
	b, stop, done := s.on, s.stop, s.done
	s.on = nil
	s.mu.Unlock()
	if b != nil {
		stop()
		_ = b.Close()
		<-done
	}
}

// Up says whether the bus is still there; one that went away is closed (Start opens it again).
func (s *Server) Up() bool {
	s.mu.Lock()
	on, c := s.on, s.cfg
	s.mu.Unlock()
	if on == nil {
		return false
	}
	b, onCan := on.(*canbus.Bus)
	failed := false
	select {
	case <-on.Done():
		failed = true
	default:
		failed = onCan && (b.State() == canbus.StateDown || s.up(c.cfg.Link) != nil)
	}
	if failed {
		if d, ok := on.(*doip.Server); ok && d.Err() != nil {
			s.Fail("%v", d.Err())
		}
		s.Stop()
		return false
	}
	if !onCan {
		return true
	}
	if err := can.RecoverBusOff(c.cfg.Link, c.cfg.Frames, c.cfg.Managed); err != nil && c.cfg.Managed.Manage {
		s.Fail("%v", err)
	}
	return true
}

// SetValues takes core's live values.
func (s *Server) SetValues(vs []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = false
	for _, v := range vs {
		s.values[v.ID] = v
	}
	s.remember()
}

// remember keeps the faults that are active for when they are not. s.mu is held.
func (s *Server) remember() {
	if s.cfg == nil {
		return
	}
	for id := range s.cfg.faults {
		if s.failing(id) {
			s.was[id] = true
		}
	}
}

func (s *Server) failing(id [3]byte) bool {
	v := s.values[s.cfg.faults[id].pt.TagID]
	on, _ := drv.Truthy(v.V)
	return on && good(v.Q)
}

// SetStale says core's live values stopped: what is asked for is refused until they come again.
func (s *Server) SetStale() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = true
}

// tester is what the control unit keeps of the one that asks: the session it opened, and whether it is let in.
type tester struct {
	who     string // its connection, for the counts
	name    string // what its writes are recorded as
	session byte
	seed    []byte
	in      []byte // the secret it was let in with: a changed one shuts it out
	heard   time.Time
}

// may says whether the tester may write and clear.
func (t *tester) may(c *compiled) bool { return len(c.secret) == 0 || bytes.Equal(t.in, c.secret) }

// sender takes an answer to who asked.
type sender interface {
	Send(ctx context.Context, answer []byte) error
}

type question struct {
	ask    []byte
	common bool // everybody was asked: only who has something to say answers
}

func (s *Server) serve(ctx context.Context, done chan struct{}, tp *isotp.Conn, common *canbus.Subscription, unit uds.ID) {
	defer close(done)
	defer common.Close()
	defer tp.Close()
	asked := make(chan question, 16)
	go func() {
		for {
			q, err := tp.Receive(ctx)
			if ctx.Err() != nil || errors.Is(err, canbus.ErrClosed) {
				return
			}
			if err == nil && len(q) > 0 {
				select {
				case asked <- question{ask: q}:
				case <-ctx.Done():
				}
			}
		}
	}()
	go func() {
		for {
			f, err := common.Receive(ctx)
			if err != nil {
				return
			}
			b := f.Payload()
			// A question to everybody is short: one frame.
			if uint32(f.ID) != unit.Common() || f.IsExtended() != unit.Extended || f.IsError() || f.IsRemote() || len(b) < 2 || b[0] == 0 || b[0] > 7 || int(b[0]) >= len(b) {
				continue
			}
			select {
			case asked <- question{ask: bytes.Clone(b[1 : 1+b[0]]), common: true}:
			case <-ctx.Done():
				return
			}
		}
	}()
	t := &tester{session: 1, who: "bus", name: "tester on " + unit.String()}
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-asked:
			s.reply(ctx, tp, t, q)
		}
	}
}

func (s *Server) reply(ctx context.Context, tp sender, t *tester, q question) {
	if time.Since(t.heard) > sessionEnds {
		t.session, t.in, t.seed = 1, nil, nil
	}
	out := make(chan []byte, 1)
	go func() { out <- s.answer(ctx, t, q.ask) }()
	wait := time.NewTimer(answerWithin)
	defer wait.Stop()
	for {
		select {
		case a := <-out:
			t.heard = time.Now()
			if len(a) > longest {
				a = []byte{uds.Refused, q.ask[0], 0x14} // the answer is too long
			}
			if a == nil || q.common && len(a) == 3 && a[0] == uds.Refused && slices.Contains([]byte{uds.CodeNoSuchService, uds.CodeNoSuchSub, uds.CodeOutOfRange, uds.CodeNotInSession, uds.CodeServiceNotNow}, a[2]) {
				return
			}
			s.st.Request(t.who)
			if a[0] == uds.Refused {
				s.st.Exception()
			}
			if err := tp.Send(ctx, a); err != nil && ctx.Err() == nil {
				s.Fail("an answer was not sent: %v", err)
			}
			return
		case <-wait.C:
			_ = tp.Send(ctx, []byte{uds.Refused, q.ask[0], uds.CodePending})
			wait.Reset(againWithin)
		case <-ctx.Done():
			<-out
			return
		}
	}
}

// answer is what a question gets: nil for nothing.
func (s *Server) answer(ctx context.Context, t *tester, q []byte) []byte {
	no := func(code byte) []byte { return []byte{uds.Refused, q[0], code} }
	yes := func(b ...byte) []byte { return append([]byte{q[0] + uds.Answered}, b...) }
	short := func(n int) bool { return len(q) < n }
	const wrongLength = 0x13
	s.mu.Lock()
	c := s.cfg
	s.mu.Unlock()
	switch q[0] {
	case uds.SvcSession:
		if len(q) != 2 {
			return no(wrongLength)
		}
		n := q[1] &^ uds.Quiet
		if n != 1 && n != 3 {
			return no(uds.CodeNoSuchSub)
		}
		t.session, t.in, t.seed = n, nil, nil
		if q[1]&uds.Quiet != 0 {
			return nil
		}
		return yes(n, 0, 50, 0x01, 0xF4) // answers in 50 ms, or in 5 s after it asked for time
	case uds.SvcTesterPresent:
		switch {
		case len(q) != 2:
			return no(wrongLength)
		case q[1] == uds.Quiet:
			return nil
		case q[1] != 0:
			return no(uds.CodeNoSuchSub)
		}
		return yes(0)
	case uds.SvcSecurity:
		return s.letIn(c, t, q, yes, no)
	case uds.SvcRead:
		if short(3) || len(q)%2 != 1 {
			return no(wrongLength)
		}
		out := yes()
		for b := q[1:]; len(b) > 0; b = b[2:] {
			id := binary.BigEndian.Uint16(b)
			data := []byte{t.session}
			if id != 0xF186 {
				var code byte
				if data, code = s.record(c, uds.Record{Service: uds.SvcRead, Number: id}); code == uds.CodeOutOfRange && len(q) > 3 {
					continue // of several, those it has
				} else if code != 0 {
					return no(code)
				}
			}
			if out = append(append(out, b[:2]...), data...); len(out) > longest {
				return no(0x14)
			}
		}
		if len(out) == 1 {
			return no(uds.CodeOutOfRange)
		}
		return out
	case uds.SvcWrite:
		if short(4) {
			return no(wrongLength)
		}
		if code := s.write(ctx, c, t, binary.BigEndian.Uint16(q[1:]), q[3:]); code != 0 {
			return no(code)
		}
		return yes(q[1], q[2])
	case uds.SvcFaults:
		return s.faults(c, q, yes, no)
	case uds.SvcClear:
		if len(q) != 4 {
			return no(wrongLength)
		}
		if !t.may(c) {
			return no(uds.CodeDenied)
		}
		if !bytes.Equal(q[1:], []byte{0xFF, 0xFF, 0xFF}) && c.faults[[3]byte(q[1:])] == nil {
			return no(uds.CodeOutOfRange)
		}
		s.clear(q[1:])
		return yes()
	case uds.SvcLive:
		return s.live(c, q, yes, no)
	case uds.SvcStored, uds.SvcPending, uds.SvcPermanent:
		s.mu.Lock()
		defer s.mu.Unlock()
		out := yes(0)
		for _, id := range c.order {
			if q[0] == uds.SvcStored && s.was[id] || q[0] == uds.SvcPending && s.failing(id) {
				out[1]++
				out = append(out, id[0], id[1])
			}
		}
		return out
	case uds.SvcClearStored:
		if !t.may(c) {
			return no(uds.CodeDenied)
		}
		s.clear([]byte{0xFF, 0xFF, 0xFF})
		return yes()
	}
	return no(uds.CodeNoSuchService)
}

// locked says whether keys are not taken for a while, after wrong ones.
func (s *Server) locked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.until)
}

// letIn is the security access: a seed, and the key made of it.
func (s *Server) letIn(c *compiled, t *tester, q []byte, yes func(...byte) []byte, no func(byte) []byte) []byte {
	switch {
	case len(c.secret) == 0:
		return no(uds.CodeNoSuchService)
	case len(q) < 2:
		return no(0x13)
	case t.session == 1:
		return no(uds.CodeServiceNotNow)
	case s.locked():
		return no(uds.CodeWaitFirst)
	case q[1] == 1 && t.may(c):
		return yes(append([]byte{1}, make([]byte, len(c.secret))...)...)
	case q[1] == 1:
		t.seed = make([]byte, len(c.secret))
		for !slices.ContainsFunc(t.seed, func(b byte) bool { return b != 0 }) {
			_, _ = rand.Read(t.seed)
		}
		return yes(append([]byte{1}, t.seed...)...)
	case q[1] != 2:
		return no(uds.CodeNoSuchSub)
	case len(t.seed) != len(c.secret): // none was asked for, or the secret changed since
		return no(0x24)
	}
	key := bytes.Clone(t.seed)
	for i := range key {
		key[i] ^= c.secret[i]
	}
	t.seed = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	if subtle.ConstantTimeCompare(key, q[2:]) == 1 {
		t.in, s.wrong = c.secret, 0
		return yes(2)
	}
	if s.wrong++; s.wrong >= 3 {
		s.wrong, s.until = 0, time.Now().Add(10*time.Second)
		s.Fail("a tester tried %d wrong keys", 3)
		return no(uds.CodeTooManyAttempts)
	}
	return no(uds.CodeWrongKey)
}

// record is a record as its tags are now, or why it is not there.
func (s *Server) record(c *compiled, k uds.Record) ([]byte, byte) {
	r := c.records[k]
	if r == nil {
		return nil, uds.CodeOutOfRange
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stale {
		return nil, uds.CodeNotNow
	}
	data := make([]byte, r.length)
	for _, x := range r.rows {
		v := s.values[x.pt.TagID]
		if !good(v.Q) || v.V == nil {
			return nil, uds.CodeNotNow
		}
		next, err := x.place.Lay(data, v.V)
		if err != nil {
			s.Fail("%s: %v", x.pt.Path, err)
			return nil, uds.CodeNotNow
		}
		data = next
	}
	return data, 0
}

// write takes a record: each of its tags that is another value than now is written, and none when one of them may not be.
func (s *Server) write(ctx context.Context, c *compiled, t *tester, id uint16, data []byte) byte {
	k := uds.Record{Service: uds.SvcRead, Number: id}
	r := c.records[k]
	if r == nil || !slices.ContainsFunc(r.rows, func(x *row) bool { return x.pt.Writable }) {
		return uds.CodeOutOfRange
	}
	if !t.may(c) {
		return uds.CodeDenied
	}
	text := r.rows[len(r.rows)-1].place.Text()
	if len(data) < r.length || len(data) > r.length && !text {
		return 0x13
	}
	now, code := s.record(c, k)
	type change struct {
		row *row
		v   any
	}
	var changes []change
	for _, x := range r.rows {
		v, err := x.place.Take(data)
		if err != nil {
			return uds.CodeOutOfRange
		}
		same := false
		if code == 0 {
			had, err := x.place.Take(now)
			same = err == nil && fmt.Sprint(had) == fmt.Sprint(v)
		}
		if b, ok := v.([]byte); ok && x.pt.DataType == "string" {
			v = string(b)
		}
		switch {
		case x.pt.Writable && (!same || len(r.rows) == 1):
			changes = append(changes, change{x, v})
		case !x.pt.Writable && !same:
			return uds.CodeOutOfRange
		}
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	for _, w := range changes {
		if err := s.w.WriteTag(ctx, w.row.pt.TagID, w.v, t.name); err != nil {
			s.Fail("%s: the write from the tester was refused: %v", w.row.pt.Path, err)
			return uds.CodeNotNow
		}
	}
	return 0
}

// faults answers how many there are with a status (19 01), which (19 02), and all it could have (19 0A).
func (s *Server) faults(c *compiled, q []byte, yes func(...byte) []byte, no func(byte) []byte) []byte {
	if len(q) < 2 || (q[1] == 1 || q[1] == 2) && len(q) != 3 || q[1] == 0x0A && len(q) != 2 {
		return no(0x13)
	}
	if q[1] != 1 && q[1] != 2 && q[1] != 0x0A {
		return no(uds.CodeNoSuchSub)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := yes(q[1], active)
	n := 0
	for _, id := range c.order {
		status := byte(0)
		switch {
		case s.failing(id):
			status = active
		case s.was[id]:
			status = stored
		}
		if q[1] != 0x0A && status&q[2] == 0 {
			continue
		}
		n++
		if q[1] != 1 {
			out = append(out, id[0], id[1], id[2], status)
		}
	}
	if q[1] == 1 {
		out = append(out, 1, byte(n>>8), byte(n)) // counted in codes of ISO 14229-1
	}
	return out
}

// clear forgets the faults that were: all, or one. One that is there now stays.
func (s *Server) clear(which []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.was {
		if !s.failing(id) && (which[0] == 0xFF && which[1] == 0xFF && which[2] == 0xFF || bytes.Equal(id[:], which)) {
			delete(s.was, id)
		}
	}
}

// live answers live data, and which there is. The malfunction lamp and the number of faults are there when the map has
// faults.
func (s *Server) live(c *compiled, q []byte, yes func(...byte) []byte, no func(byte) []byte) []byte {
	if len(q) < 2 || len(q) > 7 {
		return no(0x13)
	}
	has := func(n byte) bool {
		return c.records[uds.Record{Service: uds.SvcLive, Number: uint16(n)}] != nil || n == 1 && len(c.order) > 0
	}
	out := yes()
	code := byte(uds.CodeNoSuchSub)
	for _, n := range q[1:] {
		switch {
		case n%0x20 == 0:
			if b := uds.Numbers(n, has); n == 0 || !bytes.Equal(b, make([]byte, 4)) {
				out = append(append(out, n), b...)
			}
		case n == 1 && c.records[uds.Record{Service: uds.SvcLive, Number: 1}] == nil && len(c.order) > 0:
			s.mu.Lock()
			on := slices.ContainsFunc(c.order, s.failing)
			out = append(append(out, n), uds.Lamp(on, len(s.was))...)
			s.mu.Unlock()
		default:
			data, why := s.record(c, uds.Record{Service: uds.SvcLive, Number: uint16(n)})
			if why == 0 {
				out = append(append(out, n), data...)
			} else if why != uds.CodeOutOfRange {
				code = why
			}
		}
	}
	if len(out) == 1 {
		return no(code)
	}
	return out
}
