// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Dialer connects a connection to its device over TCP. The system goes on sending what a closed connection still holds
// for minutes, so a write long given up reaches the device when a cut line is whole again. These connections take it
// back: one closed with anything in it that the device's side has not acknowledged is reset, also when the driver's
// process ends, and the host waits for, or takes back, what a write left in it (underWay).
type Dialer struct{ of *owners }

// owners are the connections of the host that share what one Dialer dials.
type owners struct {
	mu   sync.Mutex
	list []*lines
	open map[lineIn]struct{}
}

// lineIn is one TCP line as the lines of a connection know it.
type lineIn interface {
	// sent is how much has been given to it, arrived how much of that the device's side has acknowledged, where the
	// system tells.
	sent() uint64
	arrived() (uint64, bool)
	// over: it is closed.
	over() bool
	// takeBack ends it with what is in it.
	takeBack()
}

type linesKey struct{}

// LineDialer is the Dialer for the connection that a Dial is made for (ctx is Dial's).
func LineDialer(ctx context.Context) Dialer {
	d := Dialer{&owners{open: map[lineIn]struct{}{}}}
	d.Share(ctx)
	return d
}

// Share tells that the connection that ctx dials writes over these lines too.
func (d Dialer) Share(ctx context.Context) {
	s, ok := ctx.Value(linesKey{}).(*lines)
	if !ok {
		return
	}
	d.of.mu.Lock()
	defer d.of.mu.Unlock()
	for _, o := range d.of.list {
		if o == s {
			return
		}
	}
	d.of.list = append(d.of.list, s)
	for l := range d.of.open {
		s.add(l)
	}
}

func (d Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var nd net.Dialer
	c, err := nd.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	t, ok := c.(*net.TCPConn)
	if !ok {
		return c, nil
	}
	return d.Hold(t), nil
}

// Hold is a line dialled already.
func (d Dialer) Hold(t *net.TCPConn) net.Conn {
	_ = t.SetLinger(0) // however it ends, until Close finds nothing in it
	l := &tcpLine{TCPConn: t, of: d.of}
	d.of.add(l)
	return l
}

func (o *owners) add(l lineIn) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for old := range o.open {
		if old.over() {
			delete(o.open, old)
			for _, s := range o.list {
				s.remove(old)
			}
		}
	}
	o.open[l] = struct{}{}
	for _, s := range o.list {
		s.add(l)
	}
}

func (o *owners) gone(l lineIn) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.open, l)
	for _, s := range o.list {
		s.remove(l)
	}
}

// lines are the open TCP lines of one connection.
type lines struct {
	mu   sync.Mutex
	open map[lineIn]struct{}
}

func (s *lines) add(l lineIn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[lineIn]struct{}{}
	}
	s.open[l] = struct{}{}
}

func (s *lines) remove(l lineIn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, l)
}

// loaded are the lines that hold bytes the device's side has not acknowledged, each with how far it has to come.
// Where the system does not tell, a line is loaded once a write over it was not answered.
func (s *lines) loaded(got answer) map[lineIn]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out map[lineIn]uint64
	for l := range s.open {
		to := l.sent()
		if at, known := l.arrived(); to == 0 || (known && at >= to) || (!known && got != silent) {
			continue
		}
		if out == nil {
			out = map[lineIn]uint64{}
		}
		out[l] = to
	}
	return out
}

func (s *lines) has(l lineIn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.open[l]
	return ok
}

const (
	// takenWithin is how long a line may take to bring over what a write that was given up left in it.
	takenWithin = 2 * time.Second
	// untoldFor is how long a line counts as loaded where the system does not tell.
	untoldFor = 30 * time.Second
)

// clear ends once all that the lines hold now has arrived or can no longer do so. What a write without a plain
// answer left is taken back, by ending its line, when it does not arrive in time. Where the system does not tell, the
// line may well be empty (a silent unit behind a converter whose others answer), so it is ended only for one who waits
// for the end (`asked`).
func (s *lines) clear(got answer, asked func() bool) {
	began := time.Now()
	left := s.loaded(got)
	for wait := 5 * time.Millisecond; len(left) > 0; wait = min(2*wait, 100*time.Millisecond) {
		time.Sleep(wait)
		for l, to := range left {
			at, known := l.arrived()
			switch {
			case !s.has(l), l.over(), known && at >= to, !known && time.Since(began) > untoldFor:
				delete(left, l)
			case got != plain && time.Since(began) > takenWithin && (known || asked()):
				l.takeBack()
			}
		}
	}
}

// ErrTakenBack is why a line ended that the host closed: it still held a write that had been given up.
var ErrTakenBack = errors.New("the device's side did not take a write in time: the line was closed so that the write cannot arrive later")

type tcpLine struct {
	*net.TCPConn
	of *owners
	// given counts the bytes handed to Write, passed those the system has taken from it.
	given, passed atomic.Uint64
	closed, taken atomic.Bool
}

// arrived is how many of the bytes given the device's side has acknowledged, where the system tells.
func (l *tcpLine) arrived() (uint64, bool) {
	passed := l.passed.Load()
	held, known := queued(l.TCPConn)
	if !known || held > passed {
		return 0, known
	}
	return passed - held, true
}

func (l *tcpLine) sent() uint64 { return l.given.Load() }
func (l *tcpLine) over() bool   { return false } // Close takes it off

func (l *tcpLine) Write(b []byte) (int, error) {
	l.given.Add(uint64(len(b)))
	if l.closed.Load() { // given first: Close sees this write, or this write sees it
		return 0, l.why(net.ErrClosed)
	}
	n, err := l.TCPConn.Write(b)
	l.passed.Add(uint64(n))
	if n < len(b) {
		l.given.Add(^uint64(len(b) - n - 1)) // the rest never left
	}
	return n, l.why(err)
}

func (l *tcpLine) Read(b []byte) (int, error) {
	n, err := l.TCPConn.Read(b)
	return n, l.why(err)
}

func (l *tcpLine) why(err error) error {
	if err != nil && l.taken.Load() {
		return ErrTakenBack
	}
	return err
}

func (l *tcpLine) takeBack() {
	l.taken.Store(true)
	l.closed.Store(true)
	_ = l.TCPConn.Close()
	l.of.gone(l)
}

func (l *tcpLine) Close() error {
	l.closed.Store(true)
	if at, known := l.arrived(); known && at >= l.given.Load() {
		_ = l.SetLinger(-1)
	}
	err := l.TCPConn.Close()
	l.of.gone(l)
	return err
}
