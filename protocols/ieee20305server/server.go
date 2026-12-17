// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ieee20305server is the gateway's IEEE 2030.5 server on otfabric's go-ieee20305, for DER clients of its own
// (inverters, batteries, chargers, load controllers that speak 2030.5): mutual TLS with
// TLS_ECDHE_ECDSA_WITH_AES_128_CCM_8 (tlsccm); the devices its settings card lists, by LFDI, each registered with its
// PIN; the card's programs — DER programs (a default control and live controls from tags, and controls scheduled on
// the card), load control (DRLC), pricing and messaging — given to every device; subscriptions with notifications; and
// what devices post (the status, settings, capability and availability of their DER, their mirrored meter readings,
// their responses) written to the tags the card maps, through core's write path.
package ieee20305server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/csipaus/csipserver"
	"github.com/otfabric/go-ieee20305/server"
	"github.com/otfabric/go-ieee20305/tlsccm"
)

// Config is what core serves on /config.
type Config struct {
	Version int `json:"version"`
	// CertPem (the server's certificate, then its chain) and KeyPem: blank, the server's own (made in its folder).
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
	// DeviceCaPem: the certificate authorities of the devices' certificates.
	DeviceCaPem string `json:"deviceCaPem"`
	// AllowGcm offers TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256 after CCM_8.
	AllowGcm bool `json:"allowGcm"`
	// Profile: csip (IEEE 2030.5 and CSIP) or csip-aus (CSIP-AUS: site limits, its documents).
	Profile string `json:"profile"`
	// Edition: 2018 or 2023, the edition spoken to devices.
	Edition string `json:"edition"`
	// PollRate: seconds, what lists tell devices to poll at.
	PollRate int `json:"pollRate"`
	// InBandRegistration: a device not on the list (with a certificate of the devices' authorities) may register
	// itself; it gets no programs until it is added.
	InBandRegistration bool `json:"inBandRegistration"`
	// Notifications: devices may subscribe; PrivateNotifications lets them name private addresses.
	Notifications        bool      `json:"notifications"`
	PrivateNotifications bool      `json:"privateNotifications"`
	Devices              []Device  `json:"devices"`
	Programs             []Program `json:"programs"`
	Reports              []Report  `json:"reports"`
}

// Device is one device allowed to connect.
type Device struct {
	LFDI string `json:"lfdi"`
	Name string `json:"name"`
	// PIN: its registration PIN, given to it out of band.
	PIN        uint32 `json:"pin"`
	Aggregator bool   `json:"aggregator"`
}

// Program is one function set program the gateway serves every device.
type Program struct {
	// Kind: der, drlc, pricing or messaging.
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Primacy int    `json:"primacy"`
	// Duration: seconds, the length of a live event (one starts when a value changes).
	Duration int `json:"duration"`
	// Currency (ISO 4217 number) and PriceMultiplier (a price is its value times ten to it): pricing.
	Currency        int `json:"currency"`
	PriceMultiplier int `json:"priceMultiplier"`
	// Values: the elements of its live event (default/<element>: of a DER program's default control), each a tag's
	// value or a fixed one.
	Values []Value `json:"values"`
	// Controls: a DER program's controls scheduled on the card.
	Controls []Control `json:"controls"`
}

// Value is one element of a program's event: a tag's value, or Fixed when TagID is blank.
type Value struct {
	Element string `json:"element"`
	TagID   string `json:"tagId"`
	Fixed   any    `json:"value"`
}

// Control is a DER control the card schedules: Start (Unix seconds; 0, at once) for Duration seconds.
type Control struct {
	Description string  `json:"description"`
	Start       int64   `json:"start"`
	Duration    int     `json:"duration"`
	Values      []Value `json:"values"`
}

// Report names the tag what devices post is written to: from this device (an LFDI; blank, any), at this address —
// der/status|settings|capability|availability/<element>, mirror/<reading description>, response/status.
type Report struct {
	Device  string `json:"device"`
	Address string `json:"address"`
	TagID   string `json:"tagId"`
}

// Core is what the server needs of gateway-core.
type Core interface {
	Config(ctx context.Context) (Config, error)
	Write(ctx context.Context, tagID string, v any, client string) error
}

// Server is the running IEEE 2030.5 server.
type Server struct {
	core  Core
	log   *slog.Logger
	stats *northbound.Stats
	pki   string

	mu      sync.Mutex
	cfg     Config
	values  map[string]northbound.Value // by tag ID
	srv     *server.Server
	hs      *http.Server
	addr    string
	kick    chan struct{}
	stop    context.CancelFunc
	done    chan struct{}
	onStop  func()
	state   *state
	docs    map[uint64]posted // what a request posted, until it is answered
	unknown map[string]Unknown
	count   struct{ responses, readings int }
	// multipliers: each mirrored reading's power of ten, by its mRID.
	multipliers map[string]int
	lastErr     string
	writes      chan write
}

type posted struct {
	lfdi     string
	resource string
	doc      any
}

type write struct {
	tagID, client string
	v             any
}

// Unknown is a device that connected with a certificate of the devices' authorities but is not on the list.
type Unknown struct {
	LFDI    string    `json:"lfdi"`
	SFDI    string    `json:"sfdi"`
	Address string    `json:"address"`
	At      time.Time `json:"at"`
}

// New makes a server on these core links, keeping its own certificate in pki; Start serves it.
func New(core Core, log *slog.Logger, pki string) *Server {
	return &Server{core: core, log: log, pki: pki, stats: northbound.NewStats(), values: map[string]northbound.Value{},
		kick: make(chan struct{}, 1), docs: map[uint64]posted{}, unknown: map[string]Unknown{}, writes: make(chan write, 256)}
}

// edition is the edition of the config: 2018 unless 2023.
func edition(cfg Config) sep.Edition {
	if cfg.Edition == "2023" {
		return sep.Edition2023
	}
	return sep.Edition2018
}

// Start listens on addr and serves this config. Its certificates, profile, edition and notifications are fixed until
// Stop (a config that changes them is taken by a restart); devices, programs and reports change in place.
func (s *Server) Start(addr string, cfg Config) error {
	pair, err := s.certificate(cfg)
	if err != nil {
		return err
	}
	cas := x509.NewCertPool()
	if !cas.AppendCertsFromPEM([]byte(cfg.DeviceCaPem)) {
		return errors.New("the devices' certificate authorities: no PEM certificate (the server needs them to know its devices)")
	}
	sc := server.Config{
		PeerCertificates:   tlsccm.PeerCertificates,
		DefaultEdition:     edition(cfg),
		InBandRegistration: cfg.InBandRegistration,
		Authorizer:         s.authorize,
		OnRequestDone:      s.answered,
		OnResponse:         s.response,
		Logger:             sep.NewSlogLogger(s.log.Handler()),
	}
	if cfg.PollRate > 0 {
		sc.PollRate = uint32(cfg.PollRate)
	}
	if cfg.Profile == "csip-aus" {
		sc = csipserver.Configure(sc)
		sc.DefaultEdition = edition(cfg)
	}
	if cfg.Notifications {
		sc.NotificationClient = server.NewNotificationClient(pair, cas)
		if cfg.PrivateNotifications {
			sc.NotificationURIAllowed = func(u *url.URL) bool { return u.Scheme == "https" }
		}
	}
	srv, err := server.New(sc)
	if err != nil {
		return err
	}
	inner, err := net.Listen("tcp", addr)
	if err != nil {
		_ = srv.Close()
		return err
	}
	l, err := tlsccm.NewListener(inner, pair, cas, tlsccm.Options{AllowGCM: cfg.AllowGcm, Logger: sep.NewSlogLogger(s.log.Handler())})
	if err != nil {
		_ = inner.Close()
		_ = srv.Close()
		return err
	}
	s.addr = inner.Addr().String()
	s.srv = srv
	s.state = newState()
	s.hs = &http.Server{Handler: s.counted(srv), ReadHeaderTimeout: 10 * time.Second,
		ConnState: func(c net.Conn, st http.ConnState) {
			switch st {
			case http.StateNew:
				s.stats.Join(c.RemoteAddr().String(), c.RemoteAddr().String())
			case http.StateClosed, http.StateHijacked:
				s.stats.Leave(c.RemoteAddr().String())
			}
		}}
	tlsccm.ConfigureServer(s.hs)
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	s.stop, s.done = stop, make(chan struct{})
	if err := s.sync(ctx); err != nil {
		stop()
		_ = l.Close()
		_ = srv.Close()
		return fmt.Errorf("serving the settings: %w", err)
	}
	go func() { _ = s.hs.Serve(l) }()
	go s.writer(ctx)
	go s.loop(ctx)
	return nil
}

// Addr is where the server listens (for tests).
func (s *Server) Addr() string { return s.addr }

// counted counts each request for the card's status; a refused one (401, 403) as refused.
func (s *Server) counted(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.stats.Request(r.RemoteAddr)
		sw := &status{ResponseWriter: w, code: 200}
		h.ServeHTTP(sw, r)
		switch {
		case sw.code == http.StatusUnauthorized || sw.code == http.StatusForbidden:
			s.stats.Refuse()
		case sw.code >= 500:
			s.stats.Exception()
		}
	})
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }

// Stop ends the server.
func (s *Server) Stop() {
	if s.onStop != nil {
		s.onStop()
	}
	if s.stop != nil {
		s.stop()
		<-s.done
	}
	if s.hs != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.hs.Shutdown(ctx)
	}
	if s.srv != nil {
		_ = s.srv.Close()
	}
}

// SetConfig takes a new config: its devices, programs and reports (certificates, profile, edition and notifications
// need Start).
func (s *Server) SetConfig(cfg Config) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	s.poke()
}

// SetValues takes tags' live values.
func (s *Server) SetValues(vs []northbound.Value) {
	s.mu.Lock()
	changed := false
	for _, v := range vs {
		if old, ok := s.values[v.ID]; !ok || fmt.Sprint(old.V) != fmt.Sprint(v.V) || old.Q != v.Q {
			s.values[v.ID] = v
			changed = true
		}
	}
	s.mu.Unlock()
	if changed {
		s.poke()
	}
}

func (s *Server) poke() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// loop serves the config and the values as they are: at once when either changes, and every second (an event
// scheduled to end is replaced as its time runs out).
func (s *Server) loop(ctx context.Context) {
	defer close(s.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.kick:
		}
		err := s.sync(ctx)
		s.mu.Lock()
		if err != nil && ctx.Err() == nil {
			if msg := err.Error(); msg != s.lastErr {
				s.lastErr = msg
				s.stats.Fail(msg)
			}
		} else {
			s.lastErr = ""
		}
		s.mu.Unlock()
	}
}

// writer writes what devices posted to core, one at a time, so that a request is answered without waiting for core.
func (s *Server) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case w := <-s.writes:
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := s.core.Write(wctx, w.tagID, w.v, w.client); err != nil && ctx.Err() == nil {
				s.stats.Fail(fmt.Sprintf("writing %v from %s: %v", w.v, w.client, err))
			}
			cancel()
		}
	}
}

// Status is what the card shows.
func (s *Server) Status() map[string]any {
	v := s.stats.View()
	s.mu.Lock()
	defer s.mu.Unlock()
	unknown := make([]Unknown, 0, len(s.unknown))
	for _, u := range s.unknown {
		unknown = append(unknown, u)
	}
	programs, events := 0, 0
	if s.state != nil {
		programs, events = len(s.state.programs), s.state.events()
	}
	return map[string]any{"clients": v.Clients, "requestsPerMinute": v.RequestsPerMinute, "requests": v.Requests, "exceptions": v.Exceptions,
		"refused": v.Refused, "lastError": v.LastError, "devices": len(s.cfg.Devices), "programs": programs, "events": events,
		"responses": s.count.responses, "readings": s.count.readings, "unknown": unknown}
}

// Fail notes an error the status shows.
func (s *Server) Fail(format string, a ...any) { s.stats.Fail(fmt.Sprintf(format, a...)) }

// device is the listed device of this LFDI, if any.
func (cfg Config) device(lfdi string) (Device, bool) {
	for _, d := range cfg.Devices {
		if strings.EqualFold(d.LFDI, lfdi) {
			return d, true
		}
	}
	return Device{}, false
}

// authorize refuses a device that is not on the list (unless it registers itself in band), and keeps what a request
// posts until it is answered.
func (s *Server) authorize(_ context.Context, req *server.AuthorizationRequest) error {
	lfdi := req.Principal.LFDI.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.cfg.device(lfdi); !ok && req.Subscription == "" {
		s.unknown[lfdi] = Unknown{LFDI: lfdi, SFDI: req.Principal.LFDI.SFDI().String(), Address: req.RemoteAddr, At: time.Now().UTC()}
		inBand := s.cfg.InBandRegistration && (req.Href == "/dcap" || req.Resource == "EndDeviceList" || req.Principal.EndDevice != "" && strings.HasPrefix(req.Href, req.Principal.EndDevice))
		if !inBand {
			return &server.HTTPError{Status: http.StatusForbidden, Err: fmt.Errorf("device %s is not on the server's list", lfdi)}
		}
	}
	if req.Doc != nil && (req.Method == http.MethodPost || req.Method == http.MethodPut) {
		s.docs[req.ID] = posted{lfdi: lfdi, resource: req.Resource, doc: req.Doc}
	}
	return nil
}

// done_ takes what an answered request posted: written to the tags the reports map.
func (s *Server) answered(r server.RequestReport) {
	s.mu.Lock()
	p, ok := s.docs[r.ID]
	delete(s.docs, r.ID)
	cfg := s.cfg
	// A device the server refused before asking (one it does not know, with in-band registration off): shown to add.
	if _, listed := cfg.device(r.LFDI.String()); r.Identified && !listed && r.Status == http.StatusForbidden {
		s.unknown[r.LFDI.String()] = Unknown{LFDI: r.LFDI.String(), SFDI: r.LFDI.SFDI().String(), Address: r.RemoteAddr, At: time.Now().UTC()}
	}
	s.mu.Unlock()
	if !ok || r.Status < 200 || r.Status > 299 {
		return
	}
	s.posted(cfg, p)
}

// response takes a device's Response to an event (response/status).
func (s *Server) response(_ context.Context, _ string, r any) {
	var lfdi string
	var st *sep.UInt8
	switch x := r.(type) {
	case *sep.DERControlResponse:
		lfdi, st = hexID(x.EndDeviceLFDI), x.Status
	case *sep.Response:
		lfdi, st = hexID(x.EndDeviceLFDI), x.Status
	}
	s.mu.Lock()
	s.count.responses++
	cfg := s.cfg
	s.mu.Unlock()
	if st != nil {
		s.report(cfg, lfdi, "response/status", float64(*st))
	}
}

// hexID is an LFDI as the card lists it: upper-case hex.
func hexID(b []byte) string { return strings.ToUpper(hex.EncodeToString(b)) }

// certificate is the server's: the config's, or its own (made in its folder the first time).
func (s *Server) certificate(cfg Config) (tls.Certificate, error) {
	if strings.TrimSpace(cfg.CertPem) != "" {
		pair, err := tls.X509KeyPair([]byte(cfg.CertPem), []byte(cfg.KeyPem))
		if err != nil {
			return pair, fmt.Errorf("the server's certificate: %w", err)
		}
		return pair, nil
	}
	return ownCertificate(s.pki)
}
