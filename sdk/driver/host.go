// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"google.golang.org/protobuf/proto"
)

// Host serves driver.proto for a set of protocols (one protocol family per process, D24): package grpchost serves it
// over gRPC, an in-process caller calls its methods.
type Host struct {
	family    string
	version   string
	started   time.Time
	protocols map[string]Protocol
	gate      *dialGate

	mu    sync.Mutex
	links map[string]*link
	// stopped are the connections whose application is in STOP (SetRun): a link made for one again starts so.
	stopped map[string]bool
	// closing are the links that left links and have not yet ended (retire): a stopping host waits for them too.
	closing map[*link]struct{}
	// underWay is what is being written over each connection, by its id.
	underWay map[string]*underWay
}

// NewHost is a host that dials with DefaultReconnect.
func NewHost(family, version string, protocols ...Protocol) *Host {
	return NewHostWith(family, version, Reconnect{}, protocols...)
}

// NewHostWith is a host that dials as r says (what r leaves unset is the default).
func NewHostWith(family, version string, r Reconnect, protocols ...Protocol) *Host {
	h := &Host{family: family, version: version, started: time.Now(), protocols: map[string]Protocol{}, links: map[string]*link{},
		closing: map[*link]struct{}{}, underWay: map[string]*underWay{}, stopped: map[string]bool{}, gate: newDialGate(r)}
	for _, p := range protocols {
		h.protocols[p.Info().GetType()] = p
	}
	return h
}

func (h *Host) protocol(t string) (Protocol, error) {
	p, ok := h.protocols[t]
	if !ok {
		return nil, hostError(InvalidArgument, fmt.Sprintf("this driver host (%s) has no %q protocol", h.family, t))
	}
	return p, nil
}

func (h *Host) link(id string) (*link, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.links[id]
	if !ok {
		return nil, hostError(FailedPrecondition, fmt.Sprintf("connection %s is not open on this host", id))
	}
	return l, nil
}

func (h *Host) Capabilities(context.Context, *pb.Empty) (*pb.DriverCatalog, error) {
	cat := &pb.DriverCatalog{HostVersion: h.family + "/" + h.version, Contract: Contract}
	names := make([]string, 0, len(h.protocols))
	for n := range h.protocols {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		info := proto.Clone(h.protocols[n].Info()).(*pb.ProtocolInfo)
		info.Operations = append(info.Operations, "alone")
		cat.Protocols = append(cat.Protocols, info)
	}
	return cat, nil
}

func (h *Host) Health(context.Context, *pb.Empty) (*pb.HostHealth, error) {
	h.mu.Lock()
	open := 0
	for _, l := range h.links {
		if l.state() == pb.LinkState_UP {
			open++
		}
	}
	h.mu.Unlock()
	g := h.gate
	return &pb.HostHealth{Version: h.version, UptimeS: uint64(time.Since(h.started).Seconds()), OpenConnections: uint32(open), RssBytes: RSS(),
		Goroutines: uint32(runtime.NumGoroutine()), DialsInFlight: count(g.inFlight.Load()), DialsWaiting: count(g.waiting.Load()),
		LinksInBackoff: count(g.backingOff.Load()), DialSlots: uint32(g.cfg.MaxDials), CpuMs: CPUTime()}, nil
}

func count(n int64) uint32 { return uint32(max(n, 0)) }

func (h *Host) ValidateAddress(_ context.Context, c *pb.AddressCheck) (*pb.AddressResult, error) {
	p, err := h.protocol(c.GetType())
	if err != nil {
		return nil, err
	}
	norm, err := p.Validate(&pb.Item{Address: c.GetAddress(), WireType: c.GetWireType(), Count: c.GetCount(), BitIndex: c.GetBitIndex(), StringLength: c.GetStringLength(), OptionsJson: c.GetOptionsJson()})
	if err != nil {
		return &pb.AddressResult{Ok: false, Error: err.Error()}, nil
	}
	return &pb.AddressResult{Ok: true, Normalized: norm}, nil
}

// CommandOf is how a write of an item of protocol t acts (Commander); NotCommand for a protocol that is not a
// Commander or that this host does not have.
func (h *Host) CommandOf(t string, it *pb.Item) Command {
	p, err := h.protocol(t)
	if err != nil {
		return NotCommand
	}
	if c, ok := p.(Commander); ok {
		return c.Command(it)
	}
	return NotCommand
}

// Test dials the connection on its own (it need not be open), asks what it is and measures the round trip.
func (h *Host) Test(ctx context.Context, spec *pb.ConnectionSpec) (*pb.TestResult, error) {
	p, err := h.protocol(spec.GetType())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(withConnection(ctx, spec.GetConnectionId()), h.gate.cfg.DialTimeout)
	defer cancel()
	t0 := time.Now()
	c, err := p.Dial(ctx, spec.GetConfigJson())
	if err != nil {
		key, values := Explain(err)
		return &pb.TestResult{Ok: false, Error: err.Error(), ErrorKey: key, ErrorValues: values}, nil
	}
	defer closeWithin(c, closeTimeout)
	said := &identitySaid{}
	id, err := c.Identity(context.WithValue(ctx, identityKey{}, said))
	if err != nil {
		key, values := Explain(err)
		return &pb.TestResult{Ok: false, Error: err.Error(), ErrorKey: key, ErrorValues: values, LatencyMs: uint32(time.Since(t0).Milliseconds())}, nil
	}
	r := &pb.TestResult{Ok: true, Identity: id, LatencyMs: uint32(time.Since(t0).Milliseconds())}
	if len(said.parts) > 0 && saidText(said.parts) == id {
		for _, w := range said.parts {
			r.IdentityWords = append(r.IdentityWords, &pb.Said{Message: w.Message, Values: w.Values})
		}
	}
	return r, nil
}

func (h *Host) Discover(req *pb.DiscoverRequest, stream SendStream[pb.DiscoveredDevice]) error {
	p, err := h.protocol(req.GetType())
	if err != nil {
		return err
	}
	d, ok := p.(Discoverer)
	if !ok {
		return hostError(Unimplemented, fmt.Sprintf("%s does not find devices on the network", req.GetType()))
	}
	window := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if window <= 0 || window > 2*time.Minute {
		window = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(stream.Context(), window+5*time.Second)
	defer cancel()
	return d.Discover(ctx, req, stream.Send)
}

func (h *Host) Browse(req *pb.BrowseRequest, stream SendStream[pb.BrowseNode]) error {
	p, err := h.protocol(req.GetConnection().GetType())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(withConnection(stream.Context(), req.GetConnection().GetConnectionId()), 60*time.Second)
	defer cancel()
	if mb, ok := p.(ModelBrowser); ok {
		if handled, err := mb.BrowseModel(ctx, req.GetConnection().GetConfigJson(), req, stream.Send); handled {
			return err
		}
	}
	c, err := p.Dial(ctx, req.GetConnection().GetConfigJson())
	if err != nil {
		return hostError(Unavailable, err.Error())
	}
	defer closeWithin(c, closeTimeout)
	b, ok := c.(Browser)
	if !ok {
		return hostError(Unimplemented, fmt.Sprintf("%s cannot be browsed", req.GetConnection().GetType()))
	}
	return b.Browse(ctx, req, stream.Send)
}

// Open holds a connection open and streams its link state until the core ends the call.
func (h *Host) Open(spec *pb.ConnectionSpec, stream SendStream[pb.LinkEvent]) error {
	p, err := h.protocol(spec.GetType())
	if err != nil {
		return err
	}
	l := newLink(spec, p, h.gate)
	h.mu.Lock()
	if u := h.underWay[spec.GetConnectionId()]; u != nil {
		l.underWay = u
	} else {
		h.underWay[spec.GetConnectionId()] = l.underWay
	}
	l.appStop = h.stopped[spec.GetConnectionId()]
	h.mu.Unlock()
	go l.run()
	h.mu.Lock()
	old := h.links[spec.GetConnectionId()]
	h.links[spec.GetConnectionId()] = l
	h.mu.Unlock()
	if old != nil {
		h.retire(old)
	}
	defer func() {
		h.mu.Lock()
		if h.links[spec.GetConnectionId()] == l {
			delete(h.links, spec.GetConnectionId())
		}
		h.mu.Unlock()
		h.retire(l)
	}()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-l.done:
			return nil
		case ev := <-l.events:
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// Close closes a connection and returns once it is closed (at most closeTimeout and a second): the device has had
// its goodbye (an EtherNet/IP adapter's I/O connection its Forward_Close) before the caller goes on, or stops the host.
func (h *Host) Close(_ context.Context, ref *pb.ConnectionRef) (*pb.Empty, error) {
	h.mu.Lock()
	l := h.links[ref.GetConnectionId()]
	delete(h.links, ref.GetConnectionId())
	h.mu.Unlock()
	if l != nil {
		h.retire(l)
		select {
		case <-l.ended:
		case <-time.After(closeTimeout + time.Second):
		}
	}
	return &pb.Empty{}, nil
}

// retire stops a link that left the open ones and counts it among the closing until it has ended: a stopping host
// waits for it, so that a connection whose stream ended or that was replaced still says goodbye to its device.
func (h *Host) retire(l *link) {
	h.mu.Lock()
	h.closing[l] = struct{}{}
	h.mu.Unlock()
	l.stop()
	go func() {
		<-l.ended
		h.mu.Lock()
		delete(h.closing, l)
		h.mu.Unlock()
	}()
}

// CloseAll closes every open connection and waits, at most d, until each is closed: a host that is stopping says
// goodbye to its devices (an EtherNet/IP adapter's I/O connection gets its Forward_Close) rather than leaving them to
// time the connection out.
func (h *Host) CloseAll(d time.Duration) {
	h.mu.Lock()
	links := make([]*link, 0, len(h.links)+len(h.closing))
	for id, l := range h.links {
		links = append(links, l)
		delete(h.links, id)
	}
	for l := range h.closing {
		links = append(links, l)
	}
	h.mu.Unlock()
	for _, l := range links {
		l.stop()
	}
	deadline := time.After(d)
	for _, l := range links {
		select {
		case <-l.ended:
		case <-deadline:
			return
		}
	}
}

func (h *Host) Read(ctx context.Context, b *pb.ReadBatch) (*pb.ReadResult, error) {
	l, err := h.link(b.GetConnectionId())
	if err != nil {
		return nil, err
	}
	ctx, cancel := withTimeout(ctx, b.GetTimeoutMs())
	defer cancel()
	return &pb.ReadResult{Values: l.read(ctx, b.GetItems())}, nil
}

type connectionKey struct{}

// ConnectionOf is the connection a Dial, Read, Write, Browse or Test call of the host is made for ("" outside one): a
// driver names it in Trace, for frames it sees only deep in its library (a callback that gets the call's context).
func ConnectionOf(ctx context.Context) string {
	id, _ := ctx.Value(connectionKey{}).(string)
	return id
}

func withConnection(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, connectionKey{}, id)
}

// AppStopped: the application of the connection a Dial is made for is in STOP (Host.SetRun), so the connection starts
// so (a Runner's outputs as in STOP from the first frame).
func AppStopped(ctx context.Context) bool {
	stop, _ := ctx.Value(stoppedKey{}).(bool)
	return stop
}

type stoppedKey struct{}

// WithAppStopped is ctx for a Dial while the application stops, as the host makes it (a caller that dials itself: a
// test, another host).
func WithAppStopped(ctx context.Context) context.Context {
	return context.WithValue(ctx, stoppedKey{}, true)
}

// SetRun tells a connection, and those opened for its id later, that its application went to RUN (true) or STOP: a
// Runner follows it. In-process callers only (driver.proto has no such call).
func (h *Host) SetRun(id string, run bool) {
	h.mu.Lock()
	if run {
		delete(h.stopped, id)
	} else {
		h.stopped[id] = true
	}
	l := h.links[id]
	h.mu.Unlock()
	if l != nil {
		l.setRun(run)
	}
}

// Diagnostics streams a connection's trace — the host's notes on each dial, read and write, and the driver's frames —
// while the lease lasts or until the caller stops.
func (h *Host) Diagnostics(req *pb.DiagRequest, stream SendStream[pb.DiagEvent]) error {
	id := req.GetConnectionId()
	if _, err := h.link(id); err != nil {
		return err
	}
	lease := time.Duration(req.GetLeaseS()) * time.Second
	t, stop := follow(id, lease)
	defer stop()
	logger.Info("trace started", "connection", id, "lease", time.Until(t.until).Round(time.Second).String())
	end := time.NewTimer(time.Until(t.until))
	defer end.Stop()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-end.C:
			return nil
		case ev := <-t.ch:
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// readBackTime is how long the read-back of a write may take once the write used up its own time.
const readBackTime = 2 * time.Second

func (h *Host) Write(ctx context.Context, b *pb.WriteBatch) (*pb.WriteResult, error) {
	l, err := h.link(b.GetConnectionId())
	if err != nil {
		return nil, err
	}
	caller := ctx
	ctx, cancel := withTimeout(ctx, b.GetTimeoutMs())
	defer cancel()
	res, err := l.write(WithOptions(ctx, b.GetOptions()), b.GetItems())
	if err != nil {
		return nil, hostError(Unavailable, err.Error())
	}
	if b.GetReadBack() {
		items := make([]*pb.Item, len(b.GetItems()))
		for i, w := range b.GetItems() {
			items[i] = w.GetItem()
		}
		if ctx.Err() != nil { // a command followed to the end of its time: what it left is still read
			again, stop := context.WithTimeout(caller, readBackTime)
			defer stop()
			ctx = again
		}
		back := l.read(ctx, items)
		for i := range res {
			if i < len(back) {
				res[i].ReadBack = back[i]
			}
		}
	}
	return &pb.WriteResult{Items: res}, nil
}

// Settle answers once the writes and command steps under way on a connection have ended, also those of an earlier link of
// it. NotYet: they had not when ctx ended.
func (h *Host) Settle(ctx context.Context, ref *pb.ConnectionRef) (*pb.Empty, error) {
	h.mu.Lock()
	u := h.underWay[ref.GetConnectionId()]
	h.mu.Unlock()
	if u == nil {
		_, err := h.link(ref.GetConnectionId())
		return nil, err
	}
	ended := u.ended()
	select {
	case <-ended:
		return &pb.Empty{}, nil
	case <-ctx.Done():
		return nil, hostError(NotYet, "writes are still under way")
	}
}

func withTimeout(ctx context.Context, ms uint32) (context.Context, context.CancelFunc) {
	if ms == 0 {
		ms = 10000
	}
	return context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
}

// ── link: one connection held open ───────────────────────────────────────────────────────────────────────────────

type link struct {
	spec   *pb.ConnectionSpec
	proto  Protocol
	gate   *dialGate
	events chan *pb.LinkEvent
	done   chan struct{}
	ended  chan struct{} // closed when run has returned, its last connection closed
	kick   chan struct{}
	once   sync.Once
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	conn    Conn
	appStop bool          // its application is in STOP (Host.SetRun)
	gen     int           // bumps on every new connection (native subscriptions follow it)
	lost    bool          // its connection recovers on its own (Recoverer): nothing goes through it meanwhile
	moved   chan struct{} // closed when the connection comes or goes (changes), made again at the next
	st      pb.LinkState
	reason  string
	cause   error // what the reason says, for its message key

	underWay *underWay
	// bits: one read-change-write of an integer at a time, so that two bits of one word do not undo each other.
	bits Turn
}

func newLink(spec *pb.ConnectionSpec, p Protocol, g *dialGate) *link {
	ctx, cancel := context.WithCancel(context.Background())
	return &link{spec: spec, proto: p, gate: g, events: make(chan *pb.LinkEvent, 16), done: make(chan struct{}), ended: make(chan struct{}), kick: make(chan struct{}, 1),
		ctx: ctx, cancel: cancel, underWay: &underWay{}, st: pb.LinkState_LINK_UNSPECIFIED}
}

func (l *link) state() pb.LinkState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st
}

// current is the connection to read and write through: none while it recovers (Recoverer).
func (l *link) current() (Conn, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost {
		return nil, l.gen
	}
	return l.conn, l.gen
}

// held is the connection, also while it recovers, which lost says: its native subscriptions are kept meanwhile.
func (l *link) held() (c Conn, gen int, lost bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conn, l.gen, l.lost
}

// recovering moves a connection that recovers on its own (Recoverer) to lost, with why, or back (err nil).
func (l *link) recovering(err error) {
	l.mu.Lock()
	l.lost = err != nil
	l.moveLocked()
	l.mu.Unlock()
	if err != nil {
		l.set(pb.LinkState_RECONNECTING, err.Error(), err)
		return
	}
	l.set(pb.LinkState_UP, "", nil)
}

// changes returns a channel closed when the link's connection next comes or goes: a scan class waits for it beside
// its period, so a new connection is subscribed or read at once, not a period later.
func (l *link) changes() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.moved == nil {
		l.moved = make(chan struct{})
	}
	return l.moved
}

// moveLocked wakes those waiting for changes; l.mu held.
func (l *link) moveLocked() {
	if l.moved != nil {
		close(l.moved)
		l.moved = nil
	}
}

// set moves the link to a state; cause is why (nil: none, or a reason without an error, as "closed").
func (l *link) set(st pb.LinkState, reason string, cause error) {
	l.mu.Lock()
	changed := st != l.st || reason != l.reason
	l.st, l.reason, l.cause = st, reason, cause
	l.mu.Unlock()
	if !changed {
		return
	}
	id := l.spec.GetConnectionId()
	switch st {
	case pb.LinkState_UP:
		logger.Info("connected", "connection", id)
	case pb.LinkState_DOWN, pb.LinkState_RECONNECTING:
		say(slog.LevelWarn, id, "not connected", "state", st.String(), "reason", reason)
	case pb.LinkState_OFF:
		logger.Info("closed", "connection", id)
	}
	Trace(id, "", nil, fmt.Sprintf("link %s %s", st.String(), reason))
	key, values := Explain(cause)
	ev := &pb.LinkEvent{ConnectionId: id, State: st, Reason: reason, ReasonKey: key, ReasonValues: values, AtMs: time.Now().UnixMilli()}
	select {
	case l.events <- ev:
	default: // the core is not reading; the next event says the newer state
	}
}

// run keeps the connection open: dial, and after a failure (a dial that failed, or a read or write that failed as a
// connection) dial again after the link's backoff. A dial takes one of the host's dial slots; the backoff starts from
// its base again only once the link has stayed up for the host's StableAfter.
func (l *link) run() {
	defer close(l.ended)
	cfg := l.gate.cfg
	b := backoff{base: cfg.BackoffBase, cap: cfg.BackoffCap, jitter: l.gate.jitter}
	wasUp := false
	for l.ctx.Err() == nil {
		l.mu.Lock()
		stopped := l.appStop
		l.mu.Unlock()
		c, err := l.dial(stopped)
		if l.ctx.Err() != nil {
			if err == nil {
				closeWithin(c, closeTimeout)
			}
			return
		}
		if err != nil {
			Trace(l.spec.GetConnectionId(), "", nil, "dial failed: "+err.Error())
			st := pb.LinkState_DOWN
			if wasUp {
				st = pb.LinkState_RECONNECTING
			}
			l.set(st, err.Error(), err)
			if !l.gate.sleep(l.ctx, b.next()) {
				return
			}
			continue
		}
		wasUp = true
		upAt := time.Now()
		l.mu.Lock()
		l.conn = c
		l.gen++
		l.moveLocked()
		if r, ok := c.(Runner); ok && l.appStop != stopped {
			r.SetRun(!l.appStop) // changed while it was dialled
		}
		l.mu.Unlock()
		l.set(pb.LinkState_UP, "", nil)
		var failed, recovering <-chan error
		if w, ok := c.(Watcher); ok {
			failed = w.Failed()
		}
		if r, ok := c.(Recoverer); ok {
			recovering = r.Recovering()
		}
	held:
		for {
			select {
			case <-l.ctx.Done():
				break held
			case <-l.kick:
				break held
			case err := <-failed:
				if err != nil {
					l.mu.Lock()
					l.reason, l.cause = err.Error(), err
					l.mu.Unlock()
				}
				break held
			case err := <-recovering:
				l.recovering(err)
			}
		}
		l.mu.Lock()
		l.conn, l.lost = nil, false
		l.moveLocked()
		l.mu.Unlock()
		if l.ctx.Err() == nil {
			reason, cause := l.lastReason()
			l.set(pb.LinkState_RECONNECTING, reason, cause)
		}
		closeWithin(c, closeTimeout)
		if time.Since(upAt) >= cfg.StableAfter {
			b.reset()
		}
		if !l.gate.sleep(l.ctx, b.next()) {
			return
		}
	}
}

// waitingToDial is a link's reason while it waits for a dial slot and has no failure of its own to report.
const waitingToDial = "waiting to dial: the gateway is dialling other devices"

// dial dials the device in one of the host's dial slots, waiting RECONNECTING while every slot is taken.
// setRun: the application's RUN or STOP, for the connection now and those dialled next. The connection is told under
// l.mu, so that it ends in the newest state when a dial ends meanwhile.
func (l *link) setRun(run bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appStop = !run
	if r, ok := l.conn.(Runner); ok {
		r.SetRun(run)
	}
}

func (l *link) dial(stopped bool) (Conn, error) {
	if !l.gate.tryAcquire() {
		reason, cause := l.lastReason()
		if reason == "" {
			reason = waitingToDial
		}
		l.set(pb.LinkState_RECONNECTING, reason, cause)
		if !l.gate.acquire(l.ctx) {
			return nil, l.ctx.Err()
		}
	}
	defer l.gate.release()
	ctx := context.WithValue(withConnection(l.ctx, l.spec.GetConnectionId()), linesKey{}, &l.underWay.lines)
	if stopped {
		ctx = WithAppStopped(ctx)
	}
	dctx, cancel := context.WithTimeout(ctx, l.gate.cfg.DialTimeout)
	defer cancel()
	Trace(l.spec.GetConnectionId(), "", nil, "dialing")
	return l.proto.Dial(dctx, l.spec.GetConfigJson())
}

func (l *link) lastReason() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reason, l.cause
}

// fail: the connection broke; drop it and dial again.
func (l *link) fail(err error) {
	l.mu.Lock()
	l.reason, l.cause = err.Error(), err
	l.mu.Unlock()
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// failWrite: a write failed, and the connection with it, unless the write was called off: what that left of the
// connection, the next request shows.
func (l *link) failWrite(ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	l.fail(err)
}

func (l *link) stop() {
	l.once.Do(func() {
		l.cancel()
		close(l.done)
		l.set(pb.LinkState_OFF, "closed", nil)
	})
}

// readSet is a set of items as a connection reads them, made once: bit items whole, the items by id, and the plan
// of the connection it was last read on.
type readSet struct {
	items   []*pb.Item
	whole   []*pb.Item
	byID    map[uint32]*pb.Item
	plan    ReadPlan
	planGen int
	// saidBad: the bad points the log last said this set had (0: all good).
	saidBad int
}

func newReadSet(items []*pb.Item) *readSet {
	return &readSet{items: items, whole: wholeItems(items), byID: byItemID(items), planGen: -1}
}

func (l *link) read(ctx context.Context, items []*pb.Item) []*pb.Value {
	return l.readSet(ctx, newReadSet(items), nil)
}

// readSet reads a set: by its plan on a Planner (made again for a connection dialled anew), else item by item. With
// `part`, a plan that reads in parts (PartsReader) hands each part's values to it as they come.
func (l *link) readSet(ctx context.Context, rs *readSet, part func([]*pb.Value)) []*pb.Value {
	items := rs.items
	ctx = withConnection(ctx, l.spec.GetConnectionId())
	c, gen := l.current()
	now := time.Now().UnixMilli()
	if c == nil {
		return allBad(items, QualityNotConnected, now)
	}
	id := l.spec.GetConnectionId()
	tracing := Tracing(id)
	if tracing {
		Trace(id, "", nil, fmt.Sprintf("read %d: %s", len(items), addresses(items)))
	}
	var vals []*pb.Value
	var err error
	if p, ok := c.(Planner); ok {
		if rs.plan == nil || rs.planGen != gen {
			rs.plan, rs.planGen = p.Plan(rs.whole), gen
		}
		if pr, ok := rs.plan.(PartsReader); ok && part != nil {
			vals, err = pr.ReadParts(ctx, func(v []*pb.Value) { bitValues(rs.byID, v); part(v) })
		} else {
			vals, err = rs.plan.Read(ctx)
		}
	} else {
		vals, err = c.Read(ctx, rs.whole)
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			say(slog.LevelWarn, id, "read failed", "points", len(items), "error", err.Error())
			Trace(id, "", nil, "read failed: "+err.Error())
			l.fail(err)
		}
		return allBad(items, QualityNotConnected, now)
	}
	bitValues(rs.byID, vals)
	bad, first := 0, -1
	for i, v := range vals {
		if v.GetQuality() != QualityGood {
			if first < 0 {
				first = i
			}
			bad++
		}
	}
	// Said when the set turns bad and when it is good again, not at every scan while it stays bad.
	switch {
	case bad > 0 && rs.saidBad == 0:
		at := ""
		if first < len(items) {
			at = items[first].GetAddress()
		}
		say(slog.LevelWarn, id, "points read bad", "bad", bad, "of", len(vals), "first", at, "quality", vals[first].GetQuality())
	case bad == 0 && rs.saidBad > 0:
		say(slog.LevelInfo, id, "points read good again", "of", len(vals))
	}
	rs.saidBad = bad
	if tracing {
		Trace(id, "", nil, fmt.Sprintf("read: %d good, %d bad", len(vals)-bad, bad))
	}
	return vals
}

func (l *link) write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out, err := l.writeAll(withConnection(ctx, l.spec.GetConnectionId()), items)
	id := l.spec.GetConnectionId()
	if err != nil {
		say(slog.LevelWarn, id, "write failed", "points", len(items), "error", err.Error())
	}
	if Tracing(id) {
		pts := make([]*pb.Item, len(items))
		for i, w := range items {
			pts[i] = w.GetItem()
		}
		note := fmt.Sprintf("write %d: %s", len(items), addresses(pts))
		if err != nil {
			note += " — failed: " + err.Error()
		}
		Trace(id, "", nil, note)
	}
	return out, err
}

func (l *link) writeAll(ctx context.Context, items []*pb.WriteItem) (res []*pb.WriteStatus, err error) {
	leave := l.underWay.enter()
	defer func() { l.underWay.end(ctx, answerOf(res, err), err, leave) }()
	c, _ := l.current()
	if c == nil {
		return nil, fmt.Errorf("%s is not connected", l.spec.GetConnectionId())
	}
	// Bits of integers go one at a time; the rest go to the driver together.
	out := make([]*pb.WriteStatus, len(items))
	var plain []*pb.WriteItem
	var at []int
	handed := false // an item went to the driver: whatever a later one says, the request may act
	for i, w := range items {
		if !IsBit(w.GetItem()) {
			if _, heeds := c.(AloneWriter); w.GetAlone() && !heeds && w.GetItem().GetWireType() == pb.WireType_BOOL && w.GetItem().GetBitIndex() >= 0 {
				out[i] = sharedStatus(w.GetItem())
				continue
			}
			plain, at = append(plain, w), append(at, i)
			continue
		}
		if handed && ctx.Err() != nil {
			out[i] = notReached(ctx, w.GetItem())
			continue
		}
		st, err := l.writeBit(ctx, c, w)
		if err != nil {
			l.failWrite(ctx, err)
			return nil, partOf(handed, err)
		}
		out[i], handed = st, true
	}
	if handed && ctx.Err() != nil {
		for _, i := range at {
			out[i] = notReached(ctx, items[i].GetItem())
		}
		return out, nil
	}
	if len(plain) > 0 {
		res, err := c.Write(ctx, plain)
		if err != nil {
			l.failWrite(ctx, err)
			return nil, partOf(handed, err)
		}
		for j, i := range at {
			if j < len(res) {
				out[i] = res[j]
			}
		}
	}
	return out, nil
}

// partOf is an item's error as the whole request's: NeverSent only where nothing went before it.
func partOf(handed bool, err error) error {
	var never neverSent
	if handed && errors.As(err, &never) {
		return never.error
	}
	return err
}

// notReached is an item of a request that ended before its turn.
func notReached(ctx context.Context, it *pb.Item) *pb.WriteStatus {
	err := Refusal(CauseRefused, "nothing was sent to %s: the time for the write was up before its turn", it.GetAddress())
	if errors.Is(ctx.Err(), context.Canceled) {
		err = Refusal(CauseRefused, "nothing was sent to %s: the write was called off before its turn", it.GetAddress())
	}
	return &pb.WriteStatus{ItemId: it.GetItemId(), Error: err.Error(), Cause: CauseOf(err)}
}

func sharedStatus(it *pb.Item) *pb.WriteStatus {
	err := Shared(it.GetAddress())
	return &pb.WriteStatus{ItemId: it.GetItemId(), Error: err.Error(), Cause: CauseOf(err)}
}

// writeBit writes one bit of an integer: in the device where the protocol can (BitWriter), else the integer is read, the
// bit changed and the integer written, which an item written alone does not allow. A refusal is the item's status; an
// error is the connection's.
func (l *link) writeBit(ctx context.Context, c Conn, w *pb.WriteItem) (*pb.WriteStatus, error) {
	it := w.GetItem()
	refused := func(format string, a ...any) *pb.WriteStatus {
		return &pb.WriteStatus{ItemId: it.GetItemId(), Ok: false, Error: fmt.Sprintf(format, a...)}
	}
	v, err := FromValue(w.GetValue())
	if err != nil {
		return refused("%v", err), nil
	}
	on, err := Truthy(v)
	if err != nil {
		return refused("%v", err), nil
	}
	if b, ok := c.(BitWriter); ok {
		st, done, err := b.WriteBit(ctx, it, on)
		if err != nil || done {
			return st, err
		}
	}
	if w.GetAlone() {
		return sharedStatus(it), nil
	}
	done, err := l.bits.Take(ctx)
	if err != nil {
		return nil, NeverSent(err)
	}
	defer done()
	wh := BitsOf(it)
	cur, err := c.Read(ctx, []*pb.Item{wh})
	if err != nil {
		return nil, NeverSent(err)
	}
	if len(cur) != 1 || cur[0].GetQuality() != QualityGood {
		return refused("could not read %s to change its bit", it.GetAddress()), nil
	}
	x, err := FromValue(cur[0])
	if err != nil {
		return refused("%v", err), nil
	}
	next, err := SetBit(x, int(it.GetBitIndex()), on)
	if err != nil {
		return refused("%v", err), nil
	}
	res, err := c.Write(ctx, []*pb.WriteItem{{Item: wh, Value: ToValue(it.GetItemId(), next, time.Now().UnixMilli())}})
	if err != nil {
		return nil, err
	}
	if len(res) != 1 {
		return refused("no answer"), nil
	}
	return &pb.WriteStatus{ItemId: it.GetItemId(), Ok: res[0].GetOk(), Error: res[0].GetError(), Cause: res[0].GetCause(), Pending: res[0].GetPending()}, nil
}

func allBad(items []*pb.Item, q uint32, ts int64) []*pb.Value {
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		out[i] = Bad(it.GetItemId(), q, ts)
	}
	return out
}

// closeTimeout: how long a closing connection may take before the link moves on without it.
const closeTimeout = 5 * time.Second

// CloseWait is the longest a connection takes to close (its goodbye to the device, closeTimeout, and a second): what
// a stopping host gives CloseAll.
const CloseWait = closeTimeout + time.Second

// closeWithin closes a connection, waiting at most d: a library whose Close hangs on a device that has gone must not
// stall the redial.
func closeWithin(c Conn, d time.Duration) {
	done := make(chan struct{})
	go func() {
		_ = c.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}
