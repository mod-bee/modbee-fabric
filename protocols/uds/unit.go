// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/isotp"

	"github.com/mod-bee/modbee-fabric/protocols/doip"
)

const (
	defaultTimeout = time.Second
	// pendingTimeout is how long a control unit that said "not finished yet" has for its next word (P2*).
	pendingTimeout = 5 * time.Second
	// busyAgain is when one that said it is busy is asked again.
	busyAgain = 50 * time.Millisecond
	// keepAlive is how often a session other than the default one is told that somebody is there: it ends after 5 s
	// without (S3).
	keepAlive = 2 * time.Second
	// silentFor is how long a control unit that did not answer is not asked again, when the connection has others.
	silentFor = 5 * time.Second
	// tooLate is how long is waited for answers that came too late, before the next question.
	tooLate = time.Millisecond
	// waitFirst and wrongKey are how long a control unit that did not take the key is not asked to take it again: when it
	// said that it takes none for a while, and when it said that the key is wrong. Each wrong one counts, and enough of
	// them lock it.
	waitFirst = 15 * time.Second
	wrongKey  = 10 * time.Minute
	// maxMessage is the longest message ISO-TP carries on classical CAN.
	maxMessage = 4095
)

// ErrSilent: the control unit does not answer.
var ErrSilent = errors.New("the control unit does not answer")

// ID names a control unit: on a CAN bus the identifiers of what is sent to it and of what it answers; over Ethernet its
// logical address.
type ID struct {
	To, From uint32
	Extended bool // 29-bit identifiers
	Logical  bool // To is a logical address, and there is no From
}

var idForm = regexp.MustCompile(`(?i)^(?:0x)?([0-9a-f]{1,8})(?:/(?:0x)?([0-9a-f]{1,8}))?$`)

// ParseID reads 7E0, 7E0/7E8 or 18DA10F1, or a logical address, which has four digits: 1001. Without the answer's identifier it is the usual one: 8 more, or for 29 bits
// the two addresses swapped.
func ParseID(s string) (ID, error) {
	m := idForm.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return ID{}, fmt.Errorf("a control unit is named by its request identifier (7E0), or with the one it answers on (7E0/7E8), not %q", s)
	}
	to, _ := strconv.ParseUint(m[1], 16, 32)
	if len(m[1]) == 4 && m[2] == "" {
		if to == 0 || to >= 0xE000 {
			return ID{}, fmt.Errorf("%04X is no control unit's logical address: those are 0001 to DFFF", to)
		}
		return ID{To: uint32(to), Logical: true}, nil
	}
	id := ID{To: uint32(to), Extended: len(m[1]) > 3}
	if m[2] != "" {
		from, _ := strconv.ParseUint(m[2], 16, 32)
		id.From = uint32(from)
		id.Extended = id.Extended || len(m[2]) > 3
	} else {
		from, ok := id.usual()
		if !ok {
			return ID{}, fmt.Errorf("%s: name the identifier it answers on too (%s/…)", m[1], m[1])
		}
		id.From = from
	}
	limit := uint32(0x7FF)
	if id.Extended {
		limit = 0x1FFFFFFF
	}
	if id.To > limit || id.From > limit || id.To == id.From {
		return ID{}, fmt.Errorf("%q is not a pair of CAN identifiers", s)
	}
	return id, nil
}

func (id ID) usual() (uint32, bool) {
	switch {
	case id.Logical:
		return 0, true
	case !id.Extended:
		return id.To + 8, id.To+8 <= 0x7FF
	case id.To>>16 == 0x18DA || id.To>>16 == 0x18CE:
		return id.To&0xFFFF0000 | id.To&0xFF<<8 | id.To>>8&0xFF, true
	}
	return 0, false
}

func (id ID) String() string {
	width := 3
	switch {
	case id.Extended:
		width = 8
	case id.Logical:
		width = 4
	}
	s := fmt.Sprintf("%0*X", width, id.To)
	if from, ok := id.usual(); !ok || from != id.From {
		s += fmt.Sprintf("/%0*X", width, id.From)
	}
	return s
}

// Common is the identifier on which every control unit on a bus is asked at once, or the logical address.
func (id ID) Common() uint32 {
	if id.Logical {
		return uint32(doip.Everybody)
	}
	if id.Extended {
		return 0x18DB33F1
	}
	return 0x7DF
}

// Name is what usually has these identifiers in a road vehicle ("" for others; logical addresses are the maker's own).
func (id ID) Name() string {
	switch {
	case id.Logical:
	case !id.Extended && id.To == 0x7E0, id.Extended && id.To>>8&0xFF == 0x10:
		return "Engine"
	case !id.Extended && id.To == 0x7E1, id.Extended && id.To>>8&0xFF == 0x18:
		return "Transmission"
	}
	return ""
}

// link carries whole messages to a control unit and back.
type link interface {
	Send(ctx context.Context, message []byte) error
	Receive(ctx context.Context) ([]byte, error)
	Close() error
}

// unit is a control unit the connection talks to, one question at a time.
type unit struct {
	id   ID
	c    *conn
	link link
	turn *turn

	mu     sync.Mutex
	opened bool      // its session is the connection's, and it is unlocked
	times  int       // how often it was opened
	silent time.Time // when it last did not answer
}

// turn is whose question it is: the connection that is open and a browse or a test beside it do not ask one control unit
// at once, which it does not take.
type turn struct {
	key     string
	mine    chan struct{}
	writing chan struct{} // taken from reading a record to having written it with one of its values changed
	refs    int
}

// shut are the keys that control units did not take, by the control unit and the key: the program's, so that neither a
// connection that is opened again nor a test beside it tries them again at once.
var shut = struct {
	sync.Mutex
	of map[string]refused
}{of: map[string]refused{}}

type refused struct {
	why   error
	until time.Time
}

func (u *unit) keyName() string {
	c := &u.c.cfg
	return fmt.Sprintf("%s %d %s %x", u.turn.key, c.SecurityLevel, c.SecurityMethod, c.secret)
}

// shutOut is why the connection's key is not tried now.
func (u *unit) shutOut() error {
	shut.Lock()
	defer shut.Unlock()
	r, ok := shut.of[u.keyName()]
	if !ok || !time.Now().Before(r.until) {
		return nil
	}
	return fmt.Errorf("%w; this key is not tried again before %s, so that the control unit does not lock itself", r.why, r.until.Format("15:04:05"))
}

// keepOut remembers that the control unit did not take the key.
func (u *unit) keepOut(why error) {
	wait := wrongKey
	switch {
	case is(why, CodeWaitFirst):
		wait = waitFirst
	case !is(why, CodeWrongKey, CodeTooManyAttempts):
		return
	}
	shut.Lock()
	defer shut.Unlock()
	for k, r := range shut.of {
		if time.Now().After(r.until) {
			delete(shut.of, k)
		}
	}
	shut.of[u.keyName()] = refused{why, time.Now().Add(wait)}
}

// turns are the program's, by the bus and the control unit.
var turns = struct {
	sync.Mutex
	of map[string]*turn
}{of: map[string]*turn{}}

func turnOf(where string, id ID) *turn {
	turns.Lock()
	defer turns.Unlock()
	key := where + " " + id.String()
	t := turns.of[key]
	if t == nil {
		t = &turn{key: key, mine: make(chan struct{}, 1), writing: make(chan struct{}, 1)}
		turns.of[key] = t
	}
	t.refs++
	return t
}

func (t *turn) leave() {
	turns.Lock()
	defer turns.Unlock()
	if t.refs--; t.refs == 0 {
		delete(turns.of, t.key)
	}
}

func (t *turn) take(ctx context.Context) error {
	select {
	case t.mine <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *turn) tryTake() bool {
	select {
	case t.mine <- struct{}{}:
		return true
	default:
		return false
	}
}

func (t *turn) give() { <-t.mine }

func (u *unit) close() {
	_ = u.link.Close()
	u.turn.leave()
}

func (c *conn) newUnit(id ID) (*unit, error) {
	if id.Logical != c.cfg.ethernet() {
		if id.Logical {
			return nil, fmt.Errorf("%s is a control unit's logical address over Ethernet: on a CAN bus it is named by the identifier it is asked on (7E0)", id)
		}
		return nil, fmt.Errorf("%s is a control unit's identifier on a CAN bus: over Ethernet it is named by its logical address, four hexadecimal digits (1001)", id)
	}
	if id.Logical {
		return &unit{id: id, c: c, link: c.vehicle.Link(uint16(id.To)), turn: turnOf(c.cfg.Where(), id)}, nil
	}
	l, err := isotp.Dial(c.bus, isotp.Config{TxID: canbus.ID(id.To), RxID: canbus.ID(id.From), ExtendedIDs: id.Extended,
		Padding: !c.cfg.NoPadding, FD: c.cfg.Frames == "fd", BRS: c.cfg.BRS, TimeoutBs: c.timeout, TimeoutCr: c.timeout, MaxMessageSize: maxMessage})
	if err != nil {
		return nil, err
	}
	return &unit{id: id, c: c, link: l, turn: turnOf(c.cfg.Where(), id)}, nil
}

// echoed is how many bytes of a request its answer repeats after the service.
func echoed(service byte) int {
	switch service {
	case SvcRead, SvcWrite, SvcControl, SvcFreeze:
		return 2
	case SvcRoutine:
		return 3
	case SvcWriteMemory:
		return 7 // its form, the address and how many bytes
	case SvcLive, SvcVehicle, SvcSession, SvcReset, SvcFaults, SvcSecurity, SvcTesterPresent:
		return 1
	}
	return 0
}

// exchange asks one question, and returns the answer without its service.
func (u *unit) exchange(ctx context.Context, req []byte) ([]byte, error) {
	if err := u.turn.take(ctx); err != nil {
		return nil, err
	}
	defer u.turn.give()
	return u.put(ctx, req)
}

// put is exchange in a turn that was taken.
func (u *unit) put(ctx context.Context, req []byte) ([]byte, error) {
	u.drain()
	for busy := time.Duration(0); ; busy += busyAgain {
		if err := u.link.Send(ctx, req); err != nil {
			switch {
			case u.c.gone() != nil:
				return nil, u.c.gone()
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case errors.Is(err, isotp.ErrTimeout), errors.Is(err, doip.ErrTimeout), errors.Is(err, doip.ErrNoUnit):
				return nil, u.unheard()
			}
			return nil, fmt.Errorf("asking the control unit %s: %w", u.id, err)
		}
		answer, err := u.answer(ctx, req, time.Now().Add(u.c.timeout))
		if is(err, CodeBusy) && busy < u.c.timeout {
			if err := pause(ctx, busyAgain); err != nil {
				return nil, err
			}
			continue
		}
		return answer, err
	}
}

func (u *unit) answer(ctx context.Context, req []byte, deadline time.Time) ([]byte, error) {
	n := echoed(req[0])
	for {
		wait, stop := context.WithDeadline(ctx, deadline)
		msg, err := u.link.Receive(wait)
		stop()
		switch {
		case err != nil && u.c.gone() != nil:
			return nil, u.c.gone()
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, context.DeadlineExceeded):
			return nil, u.unheard()
		case err != nil:
			return nil, fmt.Errorf("the control unit %s answers in part: %w", u.id, err)
		case len(msg) >= 3 && msg[0] == Refused && msg[1] == req[0]:
			if msg[2] == CodePending {
				deadline = time.Now().Add(max(pendingTimeout, u.c.timeout))
				continue
			}
			u.heard()
			return nil, &Refusal{Service: msg[1], Code: msg[2]}
		case len(msg) >= 1+n && msg[0] == req[0]+Answered && bytes.Equal(msg[1:1+n], req[1:1+n]):
			u.heard()
			return msg[1:], nil
		}
		// Anything else answers a question somebody else asked, or one given up.
	}
}

func (u *unit) heard() {
	u.mu.Lock()
	u.silent = time.Time{}
	u.mu.Unlock()
}

func (u *unit) unheard() error {
	u.mu.Lock()
	u.silent, u.opened = time.Now(), false
	u.mu.Unlock()
	return fmt.Errorf("%w (%s, on %s)", ErrSilent, u.id, u.c.cfg.Where())
}

// drain takes answers that came too late off the link.
func (u *unit) drain() {
	for {
		// A context that has ended already is no choice: the link may see that before the answer that is there.
		wait, stop := context.WithTimeout(context.Background(), tooLate)
		_, err := u.link.Receive(wait)
		over := wait.Err() != nil
		stop()
		if err != nil && (over || errors.Is(err, canbus.ErrClosed) || errors.Is(err, doip.ErrClosed) || u.c.gone() != nil) {
			return
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ask is exchange in the connection's session. A control unit that fell out of it (it was restarted) is brought back
// into it, and asked again.
func (u *unit) ask(ctx context.Context, req ...byte) ([]byte, error) {
	if !u.c.cfg.special() {
		return u.exchange(ctx, req)
	}
	u.mu.Lock()
	opened, times := u.opened, u.times
	u.mu.Unlock()
	if !opened {
		if err := u.open(ctx, times); err != nil {
			return nil, err
		}
	}
	answer, err := u.exchange(ctx, req)
	if opened && is(err, CodeNotInSession, CodeServiceNotNow, CodeDenied, CodeOutOfRange) && u.lost(ctx, err) {
		if err := u.open(ctx, times); err != nil {
			return nil, err
		}
		return u.exchange(ctx, req)
	}
	return answer, err
}

// lost says whether the control unit fell out of the connection's session, or is locked again.
func (u *unit) lost(ctx context.Context, why error) bool {
	if is(why, CodeDenied) && u.c.cfg.SecurityLevel > 0 {
		return true
	}
	if u.c.cfg.Session <= 1 {
		return false
	}
	b, err := u.exchange(ctx, []byte{SvcRead, 0xF1, 0x86}) // the active session
	return err == nil && len(b) == 3 && b[2] != u.c.cfg.Session || is(err) && is(why, CodeNotInSession, CodeServiceNotNow)
}

// unlocked: a seed of zeros says that no key is needed any more.
func unlocked(seed []byte) bool {
	return len(seed) > 1 && !slices.ContainsFunc(seed[1:], func(b byte) bool { return b != 0 })
}

// open brings the control unit into the connection's session, and unlocks it, unless somebody did since it was opened so
// many times. It is one turn: a seed asked for in between would make the key a wrong one.
func (u *unit) open(ctx context.Context, times int) error {
	if err := u.turn.take(ctx); err != nil {
		return err
	}
	defer u.turn.give()
	u.mu.Lock()
	done := u.opened && u.times != times
	u.mu.Unlock()
	if done {
		return nil
	}
	if u.c.cfg.SecurityLevel > 0 {
		if err := u.shutOut(); err != nil {
			return err
		}
	}
	if s := u.c.cfg.Session; s > 1 {
		if _, err := u.put(ctx, []byte{SvcSession, s}); err != nil {
			return fmt.Errorf("diagnostic session %d: %w", s, err)
		}
	}
	if l := u.c.cfg.SecurityLevel; l > 0 {
		seed, err := u.put(ctx, []byte{SvcSecurity, l})
		if err == nil && !unlocked(seed) {
			_, err = u.put(ctx, append([]byte{SvcSecurity, l + 1}, u.c.cfg.key(seed[1:])...))
		}
		if err != nil {
			err = fmt.Errorf("security access, level %d: %w", l, err)
			u.keepOut(err)
			return err
		}
	}
	u.mu.Lock()
	u.opened = true
	u.times++
	u.mu.Unlock()
	return nil
}

// keep tells a control unit in a session that somebody is still there, which it does not answer.
func (u *unit) keep(ctx context.Context) {
	u.mu.Lock()
	opened := u.opened
	u.mu.Unlock()
	if !opened || !u.turn.tryTake() {
		return // a question that is being asked says it too
	}
	defer u.turn.give()
	_ = u.link.Send(ctx, []byte{SvcTesterPresent, Quiet})
}

// away says that the control unit did not answer a moment ago.
func (u *unit) away() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.silent.IsZero() && time.Since(u.silent) < silentFor
}
