// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec60870 is what the gateway's IEC 60870-5 drivers share, on otfabric's go-iec60870-5. For every companion
// standard: the station's line (line.go, the serial line of IEC 101, 102 and 103), the last report of each point with
// its quality and time (Report, Store). For the telecontrol standards IEC 101 and IEC 104, which carry the same ASDUs:
// the whole controlling station (Conn) - the address forms (`<common address>/<object address>`, the station functions,
// files: address.go), monitored points with their quality flags and time tags, commands and set points, parameters,
// interrogations, counters, clock synchronisation, delay acquisition, files and browse. Each standard's own package
// brings its transport and link (TCP with TLS, secure authentication and redundancy for IEC 104; the serial link,
// balanced or unbalanced, for IEC 101) and hands the station to a Conn.
package iec60870

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// readable are the wire types a point reads as.
var readable = map[pb.WireType]bool{
	pb.WireType_BOOL: true, pb.WireType_INT8: true, pb.WireType_UINT8: true, pb.WireType_INT16: true, pb.WireType_UINT16: true,
	pb.WireType_INT32: true, pb.WireType_UINT32: true, pb.WireType_INT64: true, pb.WireType_FLOAT32: true,
	pb.WireType_FLOAT64: true, pb.WireType_JSON: true,
}

// functionTypes are the wire types a station function is written and read as (it reads as a time).
var functionTypes = map[pb.WireType]bool{
	pb.WireType_BOOL: true, pb.WireType_UINT8: true, pb.WireType_INT16: true, pb.WireType_INT32: true, pb.WireType_UINT32: true,
	pb.WireType_INT64: true, pb.WireType_UINT64: true, pb.WireType_FLOAT64: true, pb.WireType_DATETIME: true,
}

// firstReport: how long a read waits for a point the station has not reported yet.
const firstReport = 3 * time.Second

// Features are what a standard serves beyond points and the common station functions.
type Features struct {
	Files      bool // file transfer (IEC 104)
	Switchover bool // a redundancy group's switchover (IEC 104)
	Delay      bool // delay acquisition, C_CD_NA_1 (IEC 101)
}

// Check reads an address as this standard has it, and is its key or why it is none.
func Check(address string, f Features) (string, error) {
	a, err := parse(address)
	if err != nil {
		return "", err
	}
	if err := f.serves(a, address); err != nil {
		return "", err
	}
	return a.key(), nil
}

func (f Features) serves(a addr, address string) error {
	switch {
	case a.kind == kindFile && !f.Files:
		return fmt.Errorf("%q: this standard has no file transfer", address)
	case a.kind == kindFunction && a.fn == fnSwitchover && !f.Switchover:
		return fmt.Errorf("%q: a switchover is for an IEC 104 redundancy group", address)
	case a.kind == kindFunction && a.fn == fnDelay && !f.Delay:
		return fmt.Errorf("%q: delay acquisition is for a serial line (IEC 101)", address)
	}
	return nil
}

// Validate checks a point's address, wire type and options for a standard with these features.
func Validate(it *pb.Item, f Features) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if err := f.serves(a, it.GetAddress()); err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("a point of a station is one value")
	}
	w := it.GetWireType()
	switch a.kind {
	case kindPoint:
		if !readable[w] {
			return "", fmt.Errorf("a point is not read as %s", strings.ToLower(w.String()))
		}
		if _, err := tagOptions(it.GetOptionsJson()); err != nil {
			return "", err
		}
	case kindFunction:
		if !functionTypes[w] {
			return "", fmt.Errorf("a station function is not written as %s (a number, a bit or a time)", strings.ToLower(w.String()))
		}
	case kindFile:
		if w != pb.WireType_BYTES && w != pb.WireType_STRING {
			return "", errors.New("a file is read and written as bytes or text")
		}
	}
	return a.key(), nil
}

// Station is what the gateway asks of a station: an IEC 104 connection or redundancy group, an IEC 101 link. One that
// holds files is a Files as well, and one on a serial line a Delayer.
type Station interface {
	Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error)
	CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error)
	Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error)
	ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error
	// Send sends one ASDU; what the station answers comes to OnASDU.
	Send(ctx context.Context, a *asdu.ASDU) error
	Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
	TestCommand(ctx context.Context, ca asdu.CommonAddr) error
	ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error
	Close() error
}

// Files is a station's file transfer.
type Files interface {
	GetFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) ([]byte, error)
	PutFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, sections ...[]byte) error
	ListFiles(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) ([]asdu.FileDirectoryEntry, error)
}

// Delayer is a station's delay acquisition (C_CD_NA_1): the line's delay measured, then sent for the station to correct
// the clock synchronisations that follow.
type Delayer interface {
	MeasureDelay(ctx context.Context, ca asdu.CommonAddr) (time.Duration, error)
	SetDelay(ctx context.Context, ca asdu.CommonAddr, d time.Duration) error
}

// Options are what a standard's package tells a Conn of its station.
type Options struct {
	// Features are the addresses it serves beyond points and the common functions.
	Features Features
	// Params are the ASDU's field sizes: the global common address and the largest common and object address follow.
	Params asdu.Params
	// Originator is the originator address of what the Conn sends itself.
	Originator uint8
	// Live is why the station counts as gone, or nil.
	Live func() error
	// Identity says how the station answers (drv.Conn's Identity).
	Identity func(ctx context.Context) (string, error)
	// Switchover moves data transfer to the next path of a redundancy group; nil: one path.
	Switchover func(ctx context.Context) error
}

// Conn is the controlling station of IEC 101 and IEC 104: it keeps the last report of each point (spontaneous, cyclic or
// interrogated) with its quality flags and time tag, passes every report to the subscriptions, writes points as
// commands, runs the station functions, and interrogates on its own: after Start, at each station's end of
// initialisation, as often as the settings ask, and for a subscription while none has completed on the connection.
type Conn struct {
	*Store
	st  Station
	opt Options
	cfg App

	mu  sync.Mutex
	cas map[asdu.CommonAddr]bool // the stations heard from
	// the commands selected on the connection by handle, and who waits for a command's termination
	selected map[string]*sequence
	terms    map[int]func(*asdu.ASDU)
	termID   int
	// the commands the station owes an answer to, by station and object address
	asked map[string]*asked
	said  sync.Once // that this station confirms a cancel its own way

	interrogating atomic.Int32 // interrogations under way (begin, end)
	imu           sync.Mutex
	idle          chan struct{} // closed, and made again, each time the last interrogation under way ends

	// the reports OnASDU stored lately, and the requests waiting for one of them (delivered)
	smu     sync.Mutex
	recent  map[*asdu.ASDU]bool
	order   []*asdu.ASDU
	awaited map[*asdu.ASDU]chan struct{}

	failed    chan error
	once      sync.Once
	ready     atomic.Bool // Start ran: a state change from now on is the connection's, not the dial's
	down      atomic.Bool // Fail ran
	done      chan struct{}
	closeOnce sync.Once
}

// NewConn is a connection's controlling station, before its station is attached.
func NewConn(cfg App, o Options) *Conn {
	return &Conn{Store: NewStore(), cfg: cfg, opt: o, cas: map[asdu.CommonAddr]bool{}, failed: make(chan error, 1), done: make(chan struct{}),
		idle: make(chan struct{})}
}

// Attach gives the connection its station.
func (c *Conn) Attach(st Station) { c.st = st }

// Start runs what the connection does on its own: the first interrogation (a read waits for it), the clock and the
// counters as the settings ask.
func (c *Conn) Start() {
	c.ready.Store(true)
	c.begin()
	go c.run()
}

// Ready: Start ran.
func (c *Conn) Ready() bool { return c.ready.Load() }

// broadcast is the global common address of the connection's size (65535, or 255 with one octet).
func (c *Conn) broadcast() asdu.CommonAddr {
	if c.opt.Params.CommonAddrSize == 1 {
		return 255
	}
	return asdu.Broadcast
}

// fits is why an address's common or object address is beyond the connection's field sizes, or nil.
func (c *Conn) fits(a addr) error {
	if a.ca != asdu.Broadcast && c.opt.Params.CommonAddrSize == 1 && a.ca > 254 {
		return fmt.Errorf("common address %d: the connection's common addresses are one octet (1 to 254)", a.ca)
	}
	if size := c.opt.Params.IOASize; a.kind != kindFunction && size > 0 && size < 3 {
		if max := asdu.IOA(1)<<(8*uint(size)) - 1; a.ioa > max {
			return fmt.Errorf("object address %d: the connection's object addresses are %d octets (1 to %d)", a.ioa, size, max)
		}
	}
	return nil
}

// wire is an address's common address on the wire: 65535 names every station.
func (c *Conn) wire(ca asdu.CommonAddr) asdu.CommonAddr {
	if ca == asdu.Broadcast {
		return c.broadcast()
	}
	return ca
}

func (c *Conn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.st.Close()
}

// Failed: the station stopped answering, or the link closed (drv.Watcher).
func (c *Conn) Failed() <-chan error { return c.failed }

// Fail reports the connection as failed (once): the SDK redials.
func (c *Conn) Fail(err error) {
	if err == nil {
		err = errors.New("the station stopped answering (no reply to a test, or the link closed)")
	}
	c.down.Store(true)
	c.once.Do(func() { c.failed <- err })
}

// Down: the connection failed.
func (c *Conn) Down() bool { return c.down.Load() }

// Reinterrogate asks every station for all its points again (data transfer moved to another path).
func (c *Conn) Reinterrogate() { go c.interrogate(c.broadcast()) }

// silent is why the station counts as gone, or nil.
func (c *Conn) silent() error {
	if c.opt.Live == nil {
		return nil
	}
	return c.opt.Live()
}

// Identity: the station answers (drv.Conn).
func (c *Conn) Identity(ctx context.Context) (string, error) { return c.opt.Identity(ctx) }

// OnASDU keeps each monitored point a station reports, follows what a station says of itself (its end of
// initialisation, a new file in its directory), and passes each to the subscriptions listening.
func (c *Conn) OnASDU(a *asdu.ASDU) {
	if a == nil {
		return
	}
	defer c.stored(a)
	c.answers(a)
	if a.Cause == asdu.CauseActivationTerm {
		c.ended(a)
	}
	if a.Negative {
		return
	}
	now := NowMs()
	for _, o := range a.Objects {
		switch v := o.(type) {
		case asdu.EndOfInitialization: // the station restarted: what it holds is asked again (before Start, Start asks)
			if c.Ready() {
				go c.restarted(a.CommonAddr)
			}
			continue
		case asdu.FileDirectoryEntry:
			if a.Cause == asdu.CauseSpontaneous && c.Ready() {
				go c.fileChanged(a.CommonAddr, v)
			}
			continue
		}
		r, ok := decode(o, now)
		// Information object 0 is "irrelevant" (IEC 60870-5-101 7.2.5), never a point.
		if !ok || o.Address() == 0 {
			continue
		}
		r.Type = a.Type
		c.mu.Lock()
		c.cas[a.CommonAddr] = true
		c.mu.Unlock()
		c.Keep(pointKey(a.CommonAddr, o.Address()), r)
	}
}

// completed records a station function's completion: its address reads as when. One that went to every station
// completed for each station heard from too.
func (c *Conn) completed(ca asdu.CommonAddr, fn string) {
	now := NowMs()
	r := Report{Value: now, Quality: drv.QualityGood, At: now}
	if ca == c.broadcast() || ca == asdu.Broadcast {
		c.Keep(addr{kind: kindFunction, ca: asdu.Broadcast, fn: fn}.key(), r)
		c.mu.Lock()
		cas := make([]asdu.CommonAddr, 0, len(c.cas))
		for s := range c.cas {
			cas = append(cas, s)
		}
		c.mu.Unlock()
		for _, s := range cas {
			c.Keep(addr{kind: kindFunction, ca: s, fn: fn}.key(), r)
		}
		return
	}
	c.Keep(addr{kind: kindFunction, ca: ca, fn: fn}.key(), r)
}

// Read reads the points once, through a plan made for them.
func (c *Conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan is a scan's addresses parsed and checked against the connection's address sizes once.
type readPlan struct {
	c     *Conn
	items []*pb.Item
	addrs []addr
	errs  []error
}

// Plan parses the items' addresses and checks them against the connection's address sizes, for every scan to reuse.
func (c *Conn) Plan(items []*pb.Item) drv.ReadPlan {
	r := &readPlan{c: c, items: items, addrs: make([]addr, len(items)), errs: make([]error, len(items))}
	for i, it := range items {
		a, err := parse(it.GetAddress())
		if err == nil {
			err = c.fits(a)
		}
		r.addrs[i], r.errs[i] = a, err
	}
	return r
}

func (r *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	c := r.c
	if err := c.silent(); err != nil {
		return nil, err
	}
	out := make([]*pb.Value, len(r.items))
	deadline := time.Now().Add(firstReport)
	for i, it := range r.items {
		a := r.addrs[i]
		switch {
		case r.errs[i] != nil:
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, NowMs())
		case a.kind == kindFile:
			out[i] = c.readFile(ctx, it, a)
		case a.kind == kindFunction:
			if rep, ok := c.Last(a.key()); ok {
				out[i] = ValueOf(it, rep)
			} else { // never run on this connection
				out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, NowMs())
			}
		default:
			out[i] = c.readPoint(ctx, it, a, deadline)
		}
	}
	return out, nil
}

// readPoint is a point's last report; one the station has not reported once the interrogation under way has ended is
// asked for with a read command (C_RD_NA_1), and waited for until the deadline.
func (c *Conn) readPoint(ctx context.Context, it *pb.Item, a addr, deadline time.Time) *pb.Value {
	k, asked := a.key(), false
	reported, stop := c.awaiting(k)
	defer stop()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	for {
		if r, ok := c.Last(k); ok {
			return ValueOf(it, r)
		}
		idle, quiet := c.quiet()
		if !asked && quiet {
			asked = true
			rctx, cancel := context.WithDeadline(ctx, deadline)
			// The answer reaches OnASDU. A refusal is no answer: a point a station only sends (a protection event)
			// is not read, and may still come before the deadline.
			_, _ = c.st.Read(rctx, a.ca, a.ioa)
			cancel()
			continue
		}
		if asked {
			idle = nil // asked: only its report, or the deadline
		}
		select {
		case <-reported:
		case <-idle:
		case <-t.C:
			return drv.Bad(it.GetItemId(), drv.QualityBad, NowMs()) // not reported yet
		case <-ctx.Done():
			return drv.Bad(it.GetItemId(), drv.QualityBad, NowMs())
		}
	}
}

// awaiting tells each report kept under the key, until stop.
func (c *Conn) awaiting(k string) (reported <-chan struct{}, stop func()) {
	ch := make(chan struct{}, 1)
	return ch, c.Listen(func(key string, _ Report) {
		if key == k {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	})
}

// reportedType is the type the station reports a point as: at once when it has reported it, else when an interrogation
// under way reports it, or ends, or at the deadline (0: not reported).
func (c *Conn) reportedType(k string, deadline time.Time) asdu.TypeID {
	reported, stop := c.awaiting(k)
	defer stop()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	for {
		if r, ok := c.Last(k); ok {
			return r.Type
		}
		idle, quiet := c.quiet()
		if quiet {
			return 0
		}
		select {
		case <-reported:
		case <-idle:
		case <-t.C:
			return 0
		case <-c.done:
			return 0
		}
	}
}

// recentlyStored is how many of the latest reports stored says it has stored.
const recentlyStored = 1024

// stored: OnASDU has kept a report. go-iec60870-5's clients give a request its answers at once and the same reports to
// the handler through a queue of its own: a request returns at the station's termination while its reports may wait
// in that queue (iec104/client/handlerqueue.go, iec101's receive).
func (c *Conn) stored(a *asdu.ASDU) {
	c.smu.Lock()
	defer c.smu.Unlock()
	if ch := c.awaited[a]; ch != nil {
		close(ch)
		delete(c.awaited, a)
		return
	}
	if c.recent == nil {
		c.recent = map[*asdu.ASDU]bool{}
	}
	c.recent[a] = true
	c.order = append(c.order, a)
	if len(c.order) > recentlyStored {
		delete(c.recent, c.order[0])
		c.order = c.order[1:]
	}
}

// delivered waits until OnASDU has kept the last report among a request's answers, and so every report before it
// (the queue keeps their order), for at most the response timeout: what is known of the points is then the station's
// answer.
func (c *Conn) delivered(answers []*asdu.ASDU) {
	var last *asdu.ASDU
	for i := len(answers) - 1; i >= 0 && last == nil; i-- {
		if a := answers[i]; a != nil && !a.Negative && a.Type < asdu.C_SC_NA_1 { // a monitored type: a report
			last = a
		}
	}
	if last == nil {
		return
	}
	c.smu.Lock()
	if c.recent[last] {
		c.smu.Unlock()
		return
	}
	if c.awaited == nil {
		c.awaited = map[*asdu.ASDU]chan struct{}{}
	}
	ch := make(chan struct{})
	c.awaited[last] = ch
	c.smu.Unlock()
	t := time.NewTimer(c.cfg.timeout())
	defer t.Stop()
	select {
	case <-ch:
		return
	case <-t.C:
	case <-c.done:
	}
	c.smu.Lock()
	delete(c.awaited, last)
	c.smu.Unlock()
}

// Subscribe passes every report of these items on as it arrives (with what is known now first); a file is
// downloaded at once and again when the station announces it anew.
func (c *Conn) Subscribe(ctx context.Context, items []*pb.Item, _ uint32, send func([]*pb.Value)) (func(), error) {
	var files []addr
	seen := map[string]bool{}
	stop := c.Follow(items, func(it *pb.Item) (string, bool) {
		a, err := parse(it.GetAddress())
		if err != nil {
			return "", false
		}
		if a.kind == kindFile && !seen[a.key()] {
			seen[a.key()] = true
			files = append(files, a)
		}
		return a.key(), true
	}, send)
	// The points are the connection's interrogations' (on connecting, at a station's end of initialisation, as often as
	// the settings ask) and the reports since, which the store keeps: a subscription interrogates only while none has
	// completed on the connection (the one on connecting failed).
	go func() {
		c.settled(time.Now().Add(longRequest))
		select {
		case <-c.done:
			return
		default:
		}
		if _, done := c.Last(addr{kind: kindFunction, ca: asdu.Broadcast, fn: fnInterrogation}.key()); !done && !c.Down() {
			c.interrogate(c.broadcast())
		}
	}()
	for _, f := range files {
		go c.fetch(f)
	}
	return stop, nil
}
