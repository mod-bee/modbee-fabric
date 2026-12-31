// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ocppstation is the gateway as an OCPP charging station (OCPP 1.6J, 2.0.1 or 2.1, security profiles 0 to 3)
// to a central system it dials, on otfabric's go-ocpp: a northbound role (modbee-drivers --server ocpp) whose values
// are the gateway's tags. Its map gives each connector (EVSE) its status, its meter values by measurand and phase, a
// transaction (a tag true while one runs, and its idTag), and the tags the central system's requests write through
// core's one write path: start and stop a charge, unlock, availability, a charging limit, reset, and configuration
// keys (2.x: device model variables) of its own. It boots, heartbeats at the interval the central system gives, sends
// a status when a status tag changes, meter values every meter interval, and a transaction's start and end when its
// tag turns. It connects again, with a growing wait, whenever the connection is lost.
package ocppstation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/ocppmsg"
)

type doc = ocppmsg.Doc

const (
	configEvery   = 2 * time.Second
	statusEvery   = 5 * time.Second
	requestBudget = 10 * time.Second
	// Good is the quality of a value that is what the tag reads now (OPC DA 192).
	good = 192
)

// The wait before connecting again: retryFirst after a session the central system accepted, doubling up to retryLast
// while it does not. Variables, so a test can shorten them.
var (
	retryFirst = 5 * time.Second
	retryLast  = 2 * time.Minute
)

// firstValues is how long the station waits for core's live values before it connects without them.
const firstValues = 5 * time.Second

// Station is the charging station: its config, the mapped tags' values, and its session with the central system.
type Station struct {
	core *northbound.Core
	logf func(string, ...any)

	mu        sync.Mutex
	cfg       *Config
	values    map[string]northbound.Value
	peer      ocpp.Peer
	version   ocpp.Version
	heartbeat time.Duration
	meterIntv time.Duration
	sentState map[int]string // the status last sent per connector
	txActive  map[int]bool   // the transaction tag's value last acted on
	tx        map[int]string // each connector's transaction id
	txSeq     map[int]int
	stats     Status
	changed   chan struct{}
	first     chan struct{} // closed with the first live values
	once      sync.Once
}

// Status is what the station tells core every five seconds, for the Settings card.
type Status struct {
	Connected   bool       `json:"connected"`
	OCPPVersion string     `json:"ocppVersion"`
	Since       string     `json:"since,omitempty"`
	Registered  string     `json:"registered"` // the answer to its BootNotification: Accepted, Pending, Rejected
	Sent        int        `json:"sent"`
	Received    int        `json:"received"`
	Refused     int        `json:"refused"`
	LastError   *lastError `json:"lastError"`
}

type lastError struct {
	At      string `json:"at"`
	Message string `json:"message"`
}

// New is a station that talks to core through c.
func New(c *northbound.Core, logf func(string, ...any)) *Station {
	return &Station{core: c, logf: logf, values: map[string]northbound.Value{}, sentState: map[int]string{}, txActive: map[int]bool{},
		tx: map[int]string{}, txSeq: map[int]int{}, changed: make(chan struct{}, 1), first: make(chan struct{})}
}

func (s *Station) fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	s.logf("%s", msg)
	s.mu.Lock()
	s.stats.LastError = &lastError{At: time.Now().UTC().Format(time.RFC3339), Message: msg}
	s.mu.Unlock()
}

// Status is the station's state now.
func (s *Station) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Run is the station as the agent runs it (modbee-drivers --server ocpp): its config from core first, then connected
// to the central system until ctx ends, again after every loss and whenever its settings change.
func Run(ctx context.Context, c *northbound.Core, logf func(string, ...any)) error {
	s := New(c, logf)
	go c.Live(ctx, s.took, func(bool) {})
	go s.report(ctx)
	var cfg *Config
	for cfg == nil {
		got, err := s.fetch(ctx)
		if err != nil {
			s.fail("the station's settings from core: %v", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(configEvery):
			}
			continue
		}
		cfg = got
	}
	// The first live values come before the central system is told anything: a connector whose value is not there yet
	// would be reported unavailable.
	select {
	case <-ctx.Done():
	case <-s.first:
	case <-time.After(firstValues):
	}
	backoff := retryFirst
	for ctx.Err() == nil {
		s.mu.Lock()
		s.cfg = cfg
		s.mu.Unlock()
		sctx, cancel := context.WithCancel(ctx)
		changed := make(chan *Config, 1)
		go s.watchConfig(sctx, cfg.Version, changed)
		accepted, err := s.session(sctx, cfg)
		cancel()
		if accepted {
			backoff = retryFirst // a session the central system took: the next waits from the start again
		}
		select {
		case next := <-changed:
			cfg, backoff = next, retryFirst
			s.logf("settings changed: connecting again")
			continue
		default:
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			s.fail("%v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case next := <-changed:
			cfg = next
		case <-time.After(backoff):
		}
		if !accepted {
			backoff = min(backoff*2, retryLast)
		}
	}
	return nil
}

func (s *Station) fetch(ctx context.Context) (*Config, error) {
	var cfg Config
	rctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := s.core.Call(rctx, http.MethodGet, "/config", nil, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// watchConfig ends the session when core's config changes, handing on the new one.
func (s *Station) watchConfig(ctx context.Context, version int, changed chan<- *Config) {
	t := time.NewTicker(configEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cfg, err := s.fetch(ctx)
		if err != nil || cfg.Version == version {
			continue
		}
		s.mu.Lock()
		old := s.cfg
		s.cfg = cfg
		s.mu.Unlock()
		// The map alone changed: the session goes on with it. Anything about the connection: connect again.
		if old != nil && sameLink(old, cfg) {
			version = cfg.Version
			s.poke()
			continue
		}
		changed <- cfg
		return
	}
}

func sameLink(a, b *Config) bool {
	return a.URL == b.URL && a.Identity == b.Identity && a.OCPP == b.OCPP && a.Security == b.Security && a.Password == b.Password &&
		a.CaPem == b.CaPem && a.CertPem == b.CertPem && a.KeyPem == b.KeyPem && a.Vendor == b.Vendor && a.Model == b.Model &&
		a.SerialNumber == b.SerialNumber && a.FirmwareVersion == b.FirmwareVersion && a.Connectors == b.Connectors
}

func (s *Station) report(ctx context.Context) {
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = s.core.Call(rctx, http.MethodPost, "/status", s.Status(), nil)
		cancel()
	}
}

// took keeps the live values core sends and wakes the session.
func (s *Station) took(vs []northbound.Value) {
	s.mu.Lock()
	for _, v := range vs {
		s.values[v.ID] = v
	}
	s.mu.Unlock()
	s.once.Do(func() { close(s.first) })
	s.poke()
}

func (s *Station) poke() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// value is a mapped tag's live value, when it is good.
func (s *Station) value(tagID string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[tagID]
	if !ok || v.Q != good {
		return nil, false
	}
	return v.V, true
}

// session is one connection to the central system: it returns when the connection is lost or ctx ends, and whether
// the central system accepted the station's BootNotification.
func (s *Station) session(ctx context.Context, cfg *Config) (bool, error) {
	v, err := cfg.version()
	if err != nil {
		return false, err
	}
	endpoint, err := cfg.endpoint()
	if err != nil {
		return false, err
	}
	lost := make(chan error, 1)
	opts := []client.Option{
		client.WithHandler(v, &dispatcher{s: s}),
		client.WithPingInterval(30 * time.Second),
		client.WithStateHandler(func(st ocpp.State, err error) {
			if st == ocpp.Disconnected && err != nil {
				select {
				case lost <- err:
				default:
				}
			}
		}),
	}
	switch cfg.Security {
	case "basic", "tls":
		opts = append(opts, client.WithBasicAuth(cfg.Identity, cfg.Password))
	}
	if cfg.Security == "tls" || cfg.Security == "mtls" {
		t, err := cfg.tlsConfig()
		if err != nil {
			return false, err
		}
		opts = append(opts, client.WithTLS(t))
	} else {
		opts = append(opts, client.WithInsecureTransport())
	}
	c, err := client.New(endpoint, opts...)
	if err != nil {
		return false, err
	}
	defer func() { _ = c.Close() }()
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = c.Connect(cctx)
	cancel()
	if err != nil {
		return false, fmt.Errorf("connecting to %s: %w", endpoint, err)
	}
	s.mu.Lock()
	s.peer, s.version = c, v
	s.heartbeat, s.meterIntv = 5*time.Minute, time.Duration(max(cfg.MeterIntervalS, 1))*time.Second
	s.sentState, s.txActive = map[int]string{}, map[int]bool{}
	s.stats.Connected, s.stats.OCPPVersion, s.stats.Since, s.stats.Registered = true, v.String(), time.Now().UTC().Format(time.RFC3339), ""
	s.mu.Unlock()
	s.logf("connected to %s as %s (OCPP %s)", endpoint, cfg.Identity, v)
	defer func() {
		s.mu.Lock()
		s.peer, s.stats.Connected = nil, false
		s.mu.Unlock()
	}()
	if err := s.boot(ctx, lost); err != nil {
		return false, err
	}
	return true, s.serve(ctx, lost)
}

// call sends a request to the central system and counts it.
func (s *Station) call(ctx context.Context, name string, payload any) (doc, error) {
	s.mu.Lock()
	p := s.peer
	s.mu.Unlock()
	if p == nil {
		return nil, fmt.Errorf("%s: not connected", name)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := ocppmsg.Call(rctx, p, ocpp.ChargingStation, name, payload)
	s.mu.Lock()
	s.stats.Sent++
	s.mu.Unlock()
	if err != nil {
		s.fail("%v", err)
	}
	return resp, err
}

func (s *Station) v16() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version == ocpp.V16
}

func (s *Station) config() *Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// boot sends BootNotification until the central system accepts it, waiting the interval it gives between tries.
func (s *Station) boot(ctx context.Context, lost <-chan error) error {
	cfg := s.config()
	var req doc
	if s.v16() {
		req = doc{"chargePointVendor": orText(cfg.Vendor, "ModBee"), "chargePointModel": orText(cfg.Model, "Edge Gateway")}
		if cfg.SerialNumber != "" {
			req["chargePointSerialNumber"] = cfg.SerialNumber
		}
		if cfg.FirmwareVersion != "" {
			req["firmwareVersion"] = cfg.FirmwareVersion
		}
	} else {
		cs := doc{"vendorName": orText(cfg.Vendor, "ModBee"), "model": orText(cfg.Model, "Edge Gateway")}
		if cfg.SerialNumber != "" {
			cs["serialNumber"] = cfg.SerialNumber
		}
		if cfg.FirmwareVersion != "" {
			cs["firmwareVersion"] = cfg.FirmwareVersion
		}
		req = doc{"reason": "PowerUp", "chargingStation": cs}
	}
	for {
		resp, err := s.call(ctx, "BootNotification", req)
		if err != nil {
			return err
		}
		status := ocppmsg.Str(resp, "status")
		interval, _ := ocppmsg.Int(resp, "interval")
		s.mu.Lock()
		s.stats.Registered = status
		if interval > 0 {
			s.heartbeat = time.Duration(interval) * time.Second
		}
		s.mu.Unlock()
		if status == "Accepted" {
			return nil
		}
		wait := time.Duration(max(interval, 10)) * time.Second
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-lost:
			return err
		case <-time.After(wait):
		}
	}
}

func orText(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// serve runs the accepted session: heartbeats, statuses and transactions as their tags change, meter values on the
// meter interval.
func (s *Station) serve(ctx context.Context, lost <-chan error) error {
	s.sync(ctx)
	s.meterValues(ctx)
	s.mu.Lock()
	hb, mi := s.heartbeat, s.meterIntv
	s.mu.Unlock()
	heartbeat := time.NewTicker(hb)
	defer heartbeat.Stop()
	meter := time.NewTicker(mi)
	defer meter.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-lost:
			return fmt.Errorf("the connection to the central system was lost: %w", err)
		case <-heartbeat.C:
			_, _ = s.call(ctx, "Heartbeat", doc{})
		case <-meter.C:
			s.meterValues(ctx)
		case <-s.changed:
			s.sync(ctx)
		}
		s.mu.Lock()
		if s.heartbeat != hb {
			hb = s.heartbeat
			heartbeat.Reset(hb)
		}
		if s.meterIntv != mi {
			mi = s.meterIntv
			meter.Reset(mi)
		}
		s.mu.Unlock()
	}
}

// sync sends what changed: a connector's status, a transaction's start or end.
func (s *Station) sync(ctx context.Context) {
	cfg := s.config()
	for n := 0; n <= max(cfg.Connectors, 1); n++ {
		s.syncStatus(ctx, cfg, n)
		if n > 0 {
			s.syncTransaction(ctx, cfg, n)
		}
	}
}

// statusOf is the connector's status as its tag says (Available when it has no status tag, Unavailable while its tag
// is not good).
func (s *Station) statusOf(cfg *Config, n int) (string, bool) {
	p, ok := cfg.point(n, "status")
	if !ok {
		if n == 0 {
			return "", false
		}
		return "Available", true
	}
	v, ok := s.value(p.TagID)
	if !ok {
		return "Unavailable", true
	}
	return fmt.Sprint(v), true
}

func (s *Station) syncStatus(ctx context.Context, cfg *Config, n int) {
	st, ok := s.statusOf(cfg, n)
	if !ok {
		return
	}
	s.mu.Lock()
	same := s.sentState[n] == st
	s.mu.Unlock()
	if same {
		return
	}
	// Sent, or a status this version does not have (its schema refused it): not tried again until the tag changes.
	if err := s.statusNotification(ctx, n, st); err == nil || errors.Is(err, ocpp.ErrInvalidMessage) {
		s.mu.Lock()
		s.sentState[n] = st
		s.mu.Unlock()
	}
}

func (s *Station) statusNotification(ctx context.Context, n int, status string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	var err error
	if s.v16() {
		_, err = s.call(ctx, "StatusNotification", doc{"connectorId": n, "errorCode": "NoError", "status": status, "timestamp": now})
	} else {
		if n == 0 {
			return nil // a 2.x status is a connector's
		}
		_, err = s.call(ctx, "StatusNotification", doc{"timestamp": now, "connectorStatus": status, "evseId": n, "connectorId": 1})
	}
	return err
}

// truthy reads a tag's value as on or off.
func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		if err == nil {
			return b
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return err == nil && f != 0
	}
	return false
}

func (s *Station) syncTransaction(ctx context.Context, cfg *Config, n int) {
	p, ok := cfg.point(n, "transaction")
	if !ok {
		return
	}
	v, ok := s.value(p.TagID)
	if !ok {
		return
	}
	on := truthy(v)
	s.mu.Lock()
	was, known := s.txActive[n]
	s.mu.Unlock()
	if known && was == on {
		return
	}
	if !known && !on {
		s.mu.Lock()
		s.txActive[n] = false
		s.mu.Unlock()
		return
	}
	idTag := "ModBee"
	if ip, ok := cfg.point(n, "idTag"); ok {
		if t, ok := s.value(ip.TagID); ok && fmt.Sprint(t) != "" {
			idTag = fmt.Sprint(t)
		}
	}
	energy, hasEnergy := s.energy(cfg, n)
	now := time.Now().UTC().Format(time.RFC3339)
	var err error
	if s.v16() {
		if on {
			var resp doc
			resp, err = s.call(ctx, "StartTransaction", doc{"connectorId": n, "idTag": idTag, "meterStart": int(math.Round(energy)), "timestamp": now})
			if err == nil {
				s.mu.Lock()
				s.tx[n] = ocppmsg.Str(resp, "transactionId")
				s.mu.Unlock()
			}
		} else {
			s.mu.Lock()
			id := s.tx[n]
			s.mu.Unlock()
			txID, _ := strconv.Atoi(id)
			_, err = s.call(ctx, "StopTransaction", doc{"transactionId": txID, "meterStop": int(math.Round(energy)), "timestamp": now, "reason": "Local"})
		}
	} else {
		s.mu.Lock()
		if on {
			s.tx[n] = fmt.Sprintf("%s-%d-%d", s.cfg.Identity, n, time.Now().UnixMilli())
			s.txSeq[n] = 0
		}
		id, seq := s.tx[n], s.txSeq[n]
		s.txSeq[n]++
		s.mu.Unlock()
		ev := doc{"eventType": "Ended", "timestamp": now, "seqNo": seq, "triggerReason": "StopAuthorized",
			"transactionInfo": doc{"transactionId": id, "stoppedReason": "Local"}, "evse": doc{"id": n, "connectorId": 1}}
		if on {
			ev["eventType"], ev["triggerReason"] = "Started", "Authorized"
			ev["idToken"] = doc{"idToken": idTag, "type": "Local"}
			ev["transactionInfo"] = doc{"transactionId": id, "chargingState": "Charging"}
		}
		if hasEnergy {
			ctxName := map[bool]string{true: "Transaction.Begin", false: "Transaction.End"}[on]
			ev["meterValue"] = []any{doc{"timestamp": now, "sampledValue": []any{doc{"value": energy, "context": ctxName}}}}
		}
		_, err = s.call(ctx, "TransactionEvent", ev)
	}
	if err == nil {
		s.mu.Lock()
		s.txActive[n] = on
		if !on {
			delete(s.tx, n)
		}
		s.mu.Unlock()
	}
}

// energy is the connector's active energy import register in Wh, from its meter points.
func (s *Station) energy(cfg *Config, n int) (float64, bool) {
	for _, p := range cfg.points(n, "meter") {
		if (p.Measurand == "" || p.Measurand == "Energy.Active.Import.Register") && p.Phase == "" {
			if v, ok := s.value(p.TagID); ok {
				if f, ok := toFloat(v); ok {
					return inBase(f, p.Unit), true
				}
			}
		}
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// inBase is a value in its unit's base unit (kWh → Wh), as a 2.x transaction event's energy is sent.
func inBase(f float64, unit string) float64 {
	switch unit {
	case "kWh", "kW", "kvar", "kVA", "kvarh":
		return f * 1000
	}
	return f
}

// meterValues sends each connector's meter points: MeterValues (on 2.x a running transaction's as its update).
func (s *Station) meterValues(ctx context.Context) {
	cfg := s.config()
	now := time.Now().UTC().Format(time.RFC3339)
	for n := 0; n <= max(cfg.Connectors, 1); n++ {
		var samples []any
		for _, p := range cfg.points(n, "meter") {
			v, ok := s.value(p.TagID)
			if !ok {
				continue
			}
			f, ok := toFloat(v)
			if !ok {
				continue
			}
			sv := doc{"measurand": orText(p.Measurand, "Energy.Active.Import.Register")}
			if p.Phase != "" {
				sv["phase"] = p.Phase
			}
			if s.v16() {
				sv["value"] = strconv.FormatFloat(f, 'f', -1, 64)
				sv["context"] = "Sample.Periodic"
				if p.Unit != "" {
					sv["unit"] = p.Unit
				}
			} else {
				sv["value"] = f
				sv["context"] = "Sample.Periodic"
				if p.Unit != "" {
					sv["unitOfMeasure"] = doc{"unit": p.Unit}
				}
			}
			samples = append(samples, sv)
		}
		if len(samples) == 0 {
			continue
		}
		mv := []any{doc{"timestamp": now, "sampledValue": samples}}
		s.mu.Lock()
		id, inTx := s.tx[n]
		seq := s.txSeq[n]
		if inTx && !s.v16Locked() {
			s.txSeq[n]++
		}
		s.mu.Unlock()
		switch {
		case s.v16():
			req := doc{"connectorId": n, "meterValue": mv}
			if inTx {
				if txID, err := strconv.Atoi(id); err == nil {
					req["transactionId"] = txID
				}
			}
			_, _ = s.call(ctx, "MeterValues", req)
		case inTx:
			_, _ = s.call(ctx, "TransactionEvent", doc{"eventType": "Updated", "timestamp": now, "triggerReason": "MeterValuePeriodic", "seqNo": seq,
				"transactionInfo": doc{"transactionId": id}, "evse": doc{"id": n, "connectorId": 1}, "meterValue": mv})
		default:
			_, _ = s.call(ctx, "MeterValues", doc{"evseId": n, "meterValue": mv})
		}
	}
}

func (s *Station) v16Locked() bool { return s.version == ocpp.V16 }
