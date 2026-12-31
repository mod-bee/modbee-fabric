// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ieee20305 is the gateway as an IEEE 2030.5 client (a DER, a site's energy system) on otfabric's
// go-ieee20305 device agent: it finds the server's DeviceCapability, registers its EndDevice by the LFDI and SFDI of
// its certificate (checking the PIN when one is set), and follows its FunctionSetAssignments. The DER controls, the
// default control, demand response and load control, pricing and text messages become points — each active event
// taken by its program's primacy — and the agent answers each event with the Responses it asks for. Points written
// become the DER's status, settings, capability and availability (PUT to its DER), and readings of a MirrorUsagePoint
// posted at its post rate. CSIP and CSIP-AUS (the Australian extension: import, export, generation and load limits).
// It polls at the server's rates, or subscribes and is notified.
package ieee20305

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/agent"
	"github.com/otfabric/go-ieee20305/client"
	"github.com/otfabric/go-ieee20305/csipaus"
	"github.com/otfabric/go-ieee20305/schedule"
	"github.com/otfabric/go-ieee20305/tlsccm"
)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "ieee20305", Label: "IEEE 2030.5 (client)", Operations: []string{"read", "write", "test", "browse"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an IEEE 2030.5 point is one value")
	}
	w := it.GetWireType()
	switch {
	case p.kind == kindActive || p.kind == kindRegistered:
		if w != pb.WireType_BOOL {
			return "", errors.New("whether an event is active, or the device registered, reads as bool")
		}
	case p.kind == kindEvent || p.kind == kindText || p.kind == kindIdentity:
		if w != pb.WireType_STRING {
			return "", errors.New("this point reads as text")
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

// conn is one device's link to its server.
type conn struct {
	cfg   Config
	c     *client.Client
	a     *agent.Agent
	id    client.Identity
	log   *slog.Logger
	start time.Time

	mu       sync.Mutex
	defaults any              // the DefaultDERControl in force
	prices   map[string]price // each active TimeTariffInterval's (by href), from its ConsumptionTariffIntervals
	der      map[derResource]map[string]any
	mirror   map[string]float64
	lastErr  error
	failures int
	changed  chan struct{} // closed (and made again) at each transition of an event or the default control

	pricing sync.Mutex // one asks for a price at a time, the others wait for its answer

	failed  chan error
	once    sync.Once
	stop    context.CancelFunc
	done    chan struct{}
	notify  *http.Server
	closeMu sync.Once
}

// maxFailedPolls: polls in a row that may fail before the link is down (the agent keeps trying; the gateway shows it).
const maxFailedPolls = 3

type polls struct{ c *conn }

func (m polls) OnPoll(_ time.Duration, err error) {
	m.c.mu.Lock()
	defer m.c.mu.Unlock()
	if err == nil {
		m.c.failures, m.c.lastErr = 0, nil
		return
	}
	m.c.failures++
	if m.c.failures >= maxFailedPolls {
		m.c.lastErr = fmt.Errorf("the server at %s: %w", m.c.cfg.URL, err)
		go m.c.fail(m.c.lastErr)
	}
}
func (polls) OnEvent(agent.FunctionSet, schedule.Transition) {}
func (polls) OnResponse(agent.FunctionSet, uint8, error)     {}

func dial(ctx context.Context, cfg Config, log *slog.Logger) (*conn, error) {
	pair, roots, err := cfg.tls()
	if err != nil {
		return nil, err
	}
	// TLS_ECDHE_ECDSA_WITH_AES_128_CCM_8, the suite IEEE 2030.5 mandates (which crypto/tls lacks), then AES-128-GCM where
	// the settings allow it.
	cc := client.Config{Server: cfg.URL, HTTPClient: tlsccm.NewHTTPClient(pair, roots, tlsccm.Options{AllowGCM: !cfg.CCM8Only})}
	if cfg.Profile == profileCSIPAUS {
		cc.Codec = csipaus.Codec{}
	}
	cc.HTTPClient.Timeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	c, err := client.New(cc)
	if err != nil {
		return nil, err
	}
	x := &conn{cfg: cfg, c: c, id: client.IdentityOf(pair.Leaf), log: log, start: time.Now(), prices: map[string]price{},
		der: map[derResource]map[string]any{}, mirror: map[string]float64{}, failed: make(chan error, 1), changed: make(chan struct{})}
	ac := agent.Config{
		Client: c, Identity: x.id, Metrics: polls{x},
		// each start, end, cancel or supersede is passed on to the subscriptions at once (the agent calls these at
		// the event's own time): a control shorter than a scan's period is reported too
		OnDERControl: func(context.Context, schedule.Transition) error { x.wake(); return nil },
		OnDefaultDERControl: func(_ context.Context, d any) error {
			x.mu.Lock()
			x.defaults = d
			x.mu.Unlock()
			x.wake()
			return nil
		},
		OnEndDeviceControl: func(context.Context, schedule.Transition) error { x.wake(); return nil },
		OnTextMessage:      func(context.Context, schedule.Transition) error { x.wake(); return nil },
		OnTimeTariffInterval: func(ctx context.Context, t schedule.Transition) error {
			if tti, ok := interval(t.Event.Value); ok {
				if t.To == schedule.Active {
					x.price(ctx, tti)
				} else {
					x.mu.Lock()
					delete(x.prices, deref(tti.Href))
					x.mu.Unlock()
				}
			}
			x.wake()
			return nil
		},
	}
	if cfg.PIN > 0 {
		ac.PIN, ac.VerifyPIN = uint32(cfg.PIN), true
	}
	if cfg.PollSeconds > 0 {
		ac.PollRate = time.Duration(cfg.PollSeconds) * time.Second
	}
	if cfg.MirrorSeconds > 0 {
		ac.MirrorUsagePoint = x.usagePoint()
		ac.Readings = x.readings
		ac.PostRate = time.Duration(cfg.MirrorSeconds) * time.Second
	}
	if cfg.Notifications == "subscribe" {
		ac.NotificationURI = cfg.NotifyURL
		ac.SubscribedPollRate = 10 * time.Minute
	}
	if x.a, err = agent.New(ac); err != nil {
		return nil, err
	}
	// The link is up when the server knows the device: DeviceCapability, its time, the EndDevice (registered), the
	// PIN and the FunctionSetAssignments.
	sctx, cancel := context.WithTimeout(ctx, 3*time.Duration(cfg.TimeoutMs)*time.Millisecond)
	defer cancel()
	if err := x.a.Start(sctx); err != nil {
		x.a.Close()
		return nil, explain(err, cfg, x.id)
	}
	if cfg.Notifications == "subscribe" {
		if err := x.listen(pair); err != nil {
			x.a.Close()
			return nil, err
		}
	}
	run, stop := context.WithCancel(context.Background())
	x.stop, x.done = stop, make(chan struct{})
	go func() {
		defer close(x.done)
		if err := x.a.Run(run); err != nil && run.Err() == nil {
			x.fail(explain(err, cfg, x.id))
		}
	}()
	go x.watch(run)
	return x, nil
}

// watchEvery: how often the server's time is read between polls, so that a server gone away shows at once and not at
// the next poll, which may be minutes off.
const watchEvery = 10 * time.Second

// watch reads the server's time (a small resource) every watchEvery; one that fails takes the link down.
func (x *conn) watch(ctx context.Context) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		rctx, cancel := context.WithTimeout(ctx, time.Duration(x.cfg.TimeoutMs)*time.Millisecond)
		_, err := x.c.Time(rctx)
		cancel()
		if err != nil && ctx.Err() == nil {
			x.mu.Lock()
			x.lastErr = fmt.Errorf("the server at %s: %w", x.cfg.URL, err)
			x.mu.Unlock()
			x.fail(x.lastErr)
			return
		}
	}
}

// listen serves the notifications the server sends to the agent's subscriptions, on the notification port, over
// TLS with the notification certificate (else the device's), from clients the server's CA issued.
func (x *conn) listen(pair tls.Certificate) error {
	cert := pair
	if x.cfg.NotifyCertPem != "" {
		c, err := tls.X509KeyPair([]byte(x.cfg.NotifyCertPem), []byte(x.cfg.NotifyKeyPem))
		if err != nil {
			return fmt.Errorf("the notification certificate: %w", err)
		}
		cert = c
	}
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", x.cfg.NotifyPort))
	if err != nil {
		return fmt.Errorf("cannot listen for notifications on port %d: %w", x.cfg.NotifyPort, err)
	}
	x.notify = &http.Server{Handler: x.a.NotificationHandler(), ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}}
	go func() { _ = x.notify.ServeTLS(l, "", "") }()
	return nil
}

// explain says what a refusal most likely means.
func explain(err error, cfg Config, id client.Identity) error {
	switch {
	case errors.Is(err, client.ErrNotRegistered):
		return fmt.Errorf("the server at %s does not know this device (LFDI %s, SFDI %d): provision it there: %w", cfg.URL, id.LFDI, id.SFDI, err)
	case errors.Is(err, client.ErrPINMismatch):
		return fmt.Errorf("the server's registration PIN for this device is not %d: %w", cfg.PIN, err)
	case errors.Is(err, sep.ErrUnauthorized), errors.Is(err, sep.ErrForbidden):
		return fmt.Errorf("the server at %s refused this device's certificate (LFDI %s): %w", cfg.URL, id.LFDI, err)
	}
	return fmt.Errorf("the server at %s: %w", cfg.URL, err)
}

func (x *conn) Failed() <-chan error { return x.failed }

func (x *conn) fail(err error) { x.once.Do(func() { x.failed <- err }) }

// wake tells the subscriptions that an event or the default control changed.
func (x *conn) wake() {
	x.mu.Lock()
	close(x.changed)
	x.changed = make(chan struct{})
	x.mu.Unlock()
}

// Subscribe reports the items at once, at each transition of an event or the default control as it happens, and at
// the period for what the agent reads from the server meanwhile (the host reports only what changed).
func (x *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(max(time.Duration(periodMs)*time.Millisecond, 50*time.Millisecond))
		defer t.Stop()
		for {
			x.mu.Lock()
			changed := x.changed
			x.mu.Unlock()
			if vals, err := x.Read(ctx, items); err == nil {
				report(vals)
			} // an error is the connection's failure, which Failed tells
			select {
			case <-ctx.Done():
				return
			case <-changed:
			case <-t.C:
			}
		}
	}()
	return cancel, nil
}

func (x *conn) Close() error {
	x.closeMu.Do(func() {
		if x.notify != nil {
			_ = x.notify.Close()
		}
		if x.stop != nil {
			x.stop()
		}
		x.a.Close()
		if x.done != nil {
			<-x.done
		}
	})
	return nil
}

func (x *conn) Identity(ctx context.Context) (string, error) {
	st := x.a.State()
	if st.EndDevice != nil {
		return drv.Identified(ctx, drv.Say("IEEE 2030.5 server at {url}: device LFDI {lfdi}, SFDI {sfdi} (registered), {assignments} function set assignments",
			"url", x.cfg.URL, "lfdi", x.id.LFDI, "sfdi", x.id.SFDI, "assignments", len(st.Assignments))), nil
	}
	return drv.Identified(ctx, drv.Say("IEEE 2030.5 server at {url}: device LFDI {lfdi}, SFDI {sfdi} (not registered), {assignments} function set assignments",
		"url", x.cfg.URL, "lfdi", x.id.LFDI, "sfdi", x.id.SFDI, "assignments", len(st.Assignments))), nil
}

// price is what an active TimeTariffInterval costs, once the server told it.
type price struct {
	value float64
	told  bool
	asked time.Time
}

// priceAgain is how long after the server did not tell a price it is asked again.
const priceAgain = 30 * time.Second

// price is the price of an active TimeTariffInterval: the first of its ConsumptionTariffIntervals, asked of the server
// once, and again while it did not tell it.
func (x *conn) price(ctx context.Context, tti *sep.TimeTariffInterval) (float64, bool) {
	if tti.ConsumptionTariffIntervalListLink == nil {
		return 0, false
	}
	x.pricing.Lock()
	defer x.pricing.Unlock()
	href := deref(tti.Href)
	x.mu.Lock()
	p := x.prices[href]
	x.mu.Unlock()
	if p.told || time.Since(p.asked) < priceAgain {
		return p.value, p.told
	}
	var list sep.ConsumptionTariffIntervalList
	if err := x.c.Get(ctx, tti.ConsumptionTariffIntervalListLink.Href, &list); err == nil && len(list.ConsumptionTariffInterval) > 0 && list.ConsumptionTariffInterval[0].Price != nil {
		p.value, p.told = float64(*list.ConsumptionTariffInterval[0].Price), true
	} else if ctx.Err() != nil {
		return 0, false // not the server's doing
	}
	p.asked = time.Now()
	x.mu.Lock()
	x.prices[href] = p
	x.mu.Unlock()
	return p.value, p.told
}

// interval is a TimeTariffInterval: the base document, or CSIP-AUS's, which embeds it.
func interval(v any) (*sep.TimeTariffInterval, bool) {
	switch t := v.(type) {
	case *sep.TimeTariffInterval:
		return t, t != nil
	case *csipaus.TimeTariffInterval:
		if t != nil {
			return &t.TimeTariffInterval, true
		}
	}
	return nil, false
}

// usagePoint is the device's MirrorUsagePoint: its mRID from its LFDI, its role from the settings.
func (x *conn) usagePoint() *sep.MirrorUsagePoint {
	mup := &sep.MirrorUsagePoint{DeviceLFDI: sep.HexBinary160(x.id.LFDI[:]), PostRate: ptr(sep.UInt32(x.cfg.MirrorSeconds))}
	mup.MRID = mrid(x.id.LFDI.String(), "usage point")
	desc := sep.String32(x.cfg.MirrorDescription)
	mup.Description = &desc
	mup.RoleFlags = sep.RoleFlagsType{0x00, 0x03} // a mirror of the premises' aggregation point (the site)
	if x.cfg.MirrorRole == "der" {
		mup.RoleFlags = sep.RoleFlagsType{0x00, 0x49} // a mirror of a DER, a submeter
	}
	mup.ServiceCategoryKind = 0 // electricity
	for _, name := range readingNames {
		mup.MirrorMeterReading = append(mup.MirrorMeterReading, x.reading(name, nil))
	}
	return mup
}

// reading is one MirrorMeterReading of the mirror, with its value when it has one.
func (x *conn) reading(name string, v *float64) sep.MirrorMeterReading {
	r := readings[name]
	mmr := sep.MirrorMeterReading{ReadingType: &sep.ReadingType{
		Uom: ptr(sep.UomType(r.uom)), Kind: ptr(sep.KindType(r.kind)), FlowDirection: ptr(sep.FlowDirectionType(r.flow)),
		AccumulationBehaviour: ptr(sep.AccumulationBehaviourType(r.accumulation)), PowerOfTenMultiplier: ptr(sep.PowerOfTenMultiplierType(r.multiplier)),
	}}
	mmr.MRID = mrid(x.id.LFDI.String(), name)
	desc := sep.String32(name)
	mmr.Description = &desc
	if v != nil {
		val := sep.Int48(roundTo(*v, r.multiplier))
		now := sep.TimeType(time.Now().Unix())
		mmr.Reading = &sep.Reading{}
		mmr.Reading.Value = &val
		mmr.LastUpdateTime = &now
	}
	return mmr
}

// readings: what the agent posts at the post rate — every reading the gateway has written a value to.
func (x *conn) readings(context.Context) ([]sep.MirrorMeterReading, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []sep.MirrorMeterReading
	for _, name := range readingNames {
		if v, ok := x.mirror[name]; ok {
			out = append(out, x.reading(name, &v))
		}
	}
	return out, nil
}

func mrid(parts ...string) sep.MRIDType {
	h := sha256.Sum256([]byte(strings.Join(parts, "/")))
	return sep.MRIDType(h[:16])
}

func ptr[T any](v T) *T { return &v }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
