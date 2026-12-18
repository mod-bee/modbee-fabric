// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package openadr is the gateway's OpenADR 3 VEN (3.1.0 and 3.0.1) on otfabric's go-openadr: the programs and events
// a VTN publishes for this gateway become points (a payload's value now and next, whether a program has an event
// under way, the program's schedule), and points written become reports sent back to the VTN. Programs, events and
// the VEN's own reports are fetched on connect, again every refresh period, and at once on a notification (the VTN's
// MQTT broker, a webhook the VTN calls, or a WebSocket).
package openadr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/client"
)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "openadr", Label: "OpenADR 3 (VEN)", Operations: []string{"read", "write", "browse", "discover", "test"}}
}

var valueTypes = map[pb.WireType]bool{
	pb.WireType_FLOAT64: true, pb.WireType_FLOAT32: true, pb.WireType_INT64: true, pb.WireType_INT32: true,
	pb.WireType_BOOL: true, pb.WireType_STRING: true, pb.WireType_JSON: true,
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an OpenADR point is one value: a payload of several values reads as JSON")
	}
	w := it.GetWireType()
	switch p.kind {
	case kindActive:
		if w != pb.WireType_BOOL {
			return "", errors.New("a program's active point reads as bool")
		}
	case kindEvent:
		if w != pb.WireType_STRING {
			return "", errors.New("a program's event point reads as text (the name of the event under way)")
		}
	case kindSchedule:
		if w != pb.WireType_JSON {
			return "", errors.New("a program's schedule reads as JSON")
		}
	case kindReport:
		if w == pb.WireType_JSON {
			return "", errors.New("a report value is a number, a bool or text")
		}
		fallthrough
	default:
		if !valueTypes[w] {
			return "", fmt.Errorf("an OpenADR value reads as float64, float32, int64, int32, bool, text or JSON, not %s", w)
		}
	}
	return p.address(), nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	cfg, err := parseConfig(configJSON)
	if err != nil {
		return nil, err
	}
	return dial(ctx, cfg, slog.Default())
}

func dial(ctx context.Context, cfg Config, log *slog.Logger) (*conn, error) {
	cc, err := cfg.clientConfig()
	if err != nil {
		return nil, err
	}
	cc.Logger = log
	ven, err := client.NewVEN(cc)
	if err != nil {
		return nil, err
	}
	c := &conn{cfg: cfg, ven: ven, log: log, kick: make(chan struct{}, 1), failed: make(chan error, 1), firstSeen: map[string]time.Time{},
		changed: make(chan struct{})}
	// The link is up when the VTN answers this VEN: its own VEN object (registered when the VTN has none), then the
	// programs and events it may see.
	if err := c.register(ctx); err != nil {
		return nil, err
	}
	if err := c.refresh(ctx); err != nil {
		return nil, err
	}
	run, stop := context.WithCancel(context.Background())
	c.stop = stop
	if err := c.listen(ctx, run); err != nil {
		stop()
		return nil, err
	}
	c.done = make(chan struct{})
	go c.loop(run)
	return c, nil
}

type conn struct {
	cfg   Config
	ven   *client.VEN
	log   *slog.Logger
	venID string

	mu        sync.Mutex
	model     model
	firstSeen map[string]time.Time // an event's first sight: its "now" start, when it has one
	lastErr   error
	changed   chan struct{} // closed, and made again, at each fetch

	kick     chan struct{}
	failed   chan error
	once     sync.Once
	stop     context.CancelFunc
	done     chan struct{}
	closers  []func()
	closeOne sync.Once
}

func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) fail(err error) { c.once.Do(func() { c.failed <- err }) }

func (c *conn) Close() error {
	c.closeOne.Do(func() {
		if c.stop != nil {
			c.stop()
		}
		if c.done != nil {
			<-c.done
		}
		for i := len(c.closers) - 1; i >= 0; i-- {
			c.closers[i]()
		}
	})
	return nil
}

func (c *conn) Identity(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.venID == "" {
		return drv.Identified(ctx, drv.Say("OpenADR {version} VTN at {url}: VEN {ven} (not registered), {programs} programs, {events} events", "version", c.cfg.Version,
			"url", c.cfg.URL, "ven", c.cfg.VenName, "programs", len(c.model.programs), "events", c.model.eventCount())), nil
	}
	return drv.Identified(ctx, drv.Say("OpenADR {version} VTN at {url}: VEN {ven} ({id}), {programs} programs, {events} events", "version", c.cfg.Version,
		"url", c.cfg.URL, "ven", c.cfg.VenName, "id", c.venID, "programs", len(c.model.programs), "events", c.model.eventCount())), nil
}

// register finds this VEN's object on the VTN, by its name, and creates it when there is none. A VTN that keeps VEN
// objects for its Business Logic to make (and refuses a VEN's own) is used without one.
func (c *conn) register(ctx context.Context) error {
	vens, err := c.ven.VENs(ctx, client.VENQuery{Name: c.cfg.VenName})
	if err != nil {
		return explain(err, c.cfg)
	}
	for _, v := range vens {
		if v.Name == c.cfg.VenName {
			c.venID = v.ID
			return nil
		}
	}
	made, err := c.ven.CreateVEN(ctx, oadr.VEN{Name: c.cfg.VenName})
	switch {
	case err == nil:
		c.venID = made.ID
	case errors.Is(err, oadr.ErrForbidden), errors.Is(err, oadr.ErrNotImplemented):
		c.log.Info("the VTN does not let this VEN register itself; it reads programs and events without a VEN object", "ven", c.cfg.VenName)
	default:
		return explain(err, c.cfg)
	}
	return nil
}

// explain says what a refusal most likely means.
func explain(err error, cfg Config) error {
	var te *client.TokenError
	switch {
	case errors.As(err, &te):
		return fmt.Errorf("the VTN's token endpoint refused client %q (check the client ID and secret, and the token URL): %w", cfg.ClientID, err)
	case errors.Is(err, oadr.ErrUnauthorized):
		return fmt.Errorf("the VTN at %s did not accept this gateway's token (check the client ID and secret): %w", cfg.URL, err)
	case errors.Is(err, oadr.ErrForbidden):
		return fmt.Errorf("the VTN at %s refused client %q (its scopes or role): %w", cfg.URL, cfg.ClientID, err)
	}
	return fmt.Errorf("the VTN at %s: %w", cfg.URL, err)
}

// loop fetches again every refresh period, and at once when a notification says something changed.
func (c *conn) loop(ctx context.Context) {
	defer close(c.done)
	tick := time.NewTicker(time.Duration(c.cfg.RefreshSeconds) * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.kick:
		}
		rctx, cancel := context.WithTimeout(ctx, time.Duration(c.cfg.TimeoutMs)*3*time.Millisecond)
		err := c.refresh(rctx)
		cancel()
		if err != nil && ctx.Err() == nil {
			c.mu.Lock()
			c.lastErr = err
			c.mu.Unlock()
			c.fail(err)
			return
		}
	}
}

// notified: a notification arrived; fetch at once (one fetch covers any number of them).
func (c *conn) notified() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// refresh fetches the programs and events this VEN may see, and the reports it has sent.
func (c *conn) refresh(ctx context.Context) error {
	// A search by targets finds only what names them, and one without may leave targeted objects out (a VTN may
	// show them only to a search that names them): both, when the VEN has targets.
	searches := [][]string{nil}
	if t := c.cfg.targets(); len(t) > 0 {
		searches = append(searches, t)
	}
	var m model
	progs, events := map[string]bool{}, map[string]bool{}
	for _, targets := range searches {
		for p, err := range client.Each(ctx, func(ctx context.Context, pg client.Page) ([]oadr.Program, error) {
			return c.ven.Programs(ctx, client.ProgramQuery{Targets: targets, TargetType: c.cfg.TargetType, Page: pg})
		}) {
			if err != nil {
				return explain(err, c.cfg)
			}
			if !progs[p.ID] {
				progs[p.ID] = true
				m.programs = append(m.programs, p)
			}
		}
		for e, err := range client.Each(ctx, func(ctx context.Context, pg client.Page) ([]oadr.Event, error) {
			return c.ven.Events(ctx, client.EventQuery{Targets: targets, TargetType: c.cfg.TargetType, Page: pg})
		}) {
			if err != nil {
				return explain(err, c.cfg)
			}
			if !events[e.ID] {
				events[e.ID] = true
				m.events = append(m.events, e)
			}
		}
	}
	for r, err := range client.Each(ctx, func(ctx context.Context, pg client.Page) ([]oadr.Report, error) {
		return c.ven.Reports(ctx, client.ReportQuery{ClientName: c.cfg.VenName, Page: pg})
	}) {
		if err != nil {
			return explain(err, c.cfg)
		}
		if r.ClientName == c.cfg.VenName {
			m.reports = append(m.reports, r)
		}
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]time.Time{}
	for _, e := range m.events {
		key := e.ID + "@" + e.Modified.String()
		at, ok := c.firstSeen[key]
		if !ok {
			at = now
		}
		seen[key] = at
	}
	c.firstSeen = seen
	m.lay(now, func(e oadr.Event) time.Time { return seen[e.ID+"@"+e.Modified.String()] })
	c.model = m
	c.lastErr = nil
	close(c.changed)
	c.changed = make(chan struct{})
	return nil
}

// Subscribe reports the points at once, after each fetch (every refresh period, and at once on a notification), and
// at each start and end of an interval, when a payload's value now, the next one, and whether an event is under way
// change (the host reports only what changed).
func (c *conn) Subscribe(_ context.Context, items []*pb.Item, _ uint32, report func([]*pb.Value)) (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		t := time.NewTimer(time.Hour)
		defer t.Stop()
		for {
			c.mu.Lock()
			changed := c.changed
			next := c.model.nextChange(time.Now())
			c.mu.Unlock()
			if vals, err := c.Read(ctx, items); err == nil {
				report(vals)
			} // an error is the connection's failure, which Failed tells
			var at <-chan time.Time
			if !next.IsZero() {
				t.Reset(time.Until(next))
				at = t.C
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			case <-at:
			}
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
	}()
	return cancel, nil
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastErr != nil {
		return nil, c.lastErr
	}
	now := time.Now()
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		p, err := parse(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now.UnixMilli())
			continue
		}
		out[i] = c.model.value(it, p, now)
	}
	return out, nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		out[i] = st
		if err := c.report(ctx, w); err != nil {
			st.Error = err.Error()
			continue
		}
		st.Ok = true
	}
	return out, nil
}
