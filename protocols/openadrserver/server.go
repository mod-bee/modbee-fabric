// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package openadrserver is the gateway's OpenADR 3.1.0 VTN on otfabric's go-openadr, for VENs of its own (chargers,
// batteries, building systems that speak OpenADR): the programs on its settings card, each with a live event whose
// payloads are gateway tags' values (a price, a limit, a level) and change when the tags do; the reports VENs send
// written to the tags the card names, through core's write path. VENs sign in with the OAuth 2 client credentials the
// card gives them, and are told of changes by webhook or WebSocket.
package openadrserver

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-openadr/auth"
	"github.com/otfabric/go-openadr/client"
	"github.com/otfabric/go-openadr/notification/webhook"
	"github.com/otfabric/go-openadr/server"
	"github.com/otfabric/go-openadr/server/storage"
)

// Config is what core serves on /config.
type Config struct {
	Version int `json:"version"`
	// PublicURL is the VTN's URL as VENs reach it (what /auth/server answers); blank: this host and port.
	PublicURL string    `json:"publicUrl"`
	Clients   []Client  `json:"clients"`
	Programs  []Program `json:"programs"`
	// Webhooks: subscriptions may name webhooks; InsecureWebhooks lets them be http or private addresses.
	Webhooks         bool `json:"webhooks"`
	InsecureWebhooks bool `json:"insecureWebhooks"`
	WebSocket        bool `json:"websocket"`
	// CertPem and KeyPem: the VTN answers HTTPS with them; blank: plain HTTP.
	CertPem string `json:"certPem"`
	KeyPem  string `json:"keyPem"`
}

// Client is one VEN (or Business Logic client) allowed to sign in.
type Client struct {
	ID      string   `json:"clientId"`
	Secret  string   `json:"secret"`
	Role    string   `json:"role"` // ven or bl
	VenName string   `json:"venName"`
	Targets []string `json:"targets"`
}

// Program is one program the gateway publishes.
type Program struct {
	Name     string    `json:"name"`
	Targets  []string  `json:"targets"`
	Priority *int      `json:"priority"`
	Payloads []Payload `json:"payloads"`
	Reports  []Report  `json:"reports"`
}

// Payload is one payload of a program's live event, the value of a tag.
type Payload struct {
	Type     string `json:"type"`
	TagID    string `json:"tagId"`
	Units    string `json:"units"`
	Currency string `json:"currency"`
}

// Report names the tag a report's value is written to: of this type, from this VEN (blank: any), for this resource
// (blank: the VEN as a whole).
type Report struct {
	Type     string `json:"type"`
	Ven      string `json:"ven"`
	Resource string `json:"resource"`
	TagID    string `json:"tagId"`
}

// Core is what the VTN needs of gateway-core.
type Core interface {
	Config(ctx context.Context) (Config, error)
	Write(ctx context.Context, tagID string, v any, client string) error
}

// Server is the running VTN.
type Server struct {
	core  Core
	log   *slog.Logger
	stats *northbound.Stats
	// passes counts the loop's passes (each reads the VTN through and publishes)
	passes atomic.Int64

	mu      sync.Mutex
	cfg     Config
	values  map[string]northbound.Value // by tag ID
	written map[string]string           // the last report value written to each tag, as text
	vtn     *server.Server
	bl      *client.BL
	blID    string
	blKey   string
	srv     *http.Server
	addr    string
	kick    chan struct{}
	stop    context.CancelFunc
	done    chan struct{}
	count   struct{ programs, events, vens, reports int }
	lastErr string
	onStop  func()
}

// New makes a VTN on these core links; Start serves it.
func New(core Core, log *slog.Logger) *Server {
	key := make([]byte, 24)
	_, _ = rand.Read(key)
	return &Server{core: core, log: log, stats: northbound.NewStats(), values: map[string]northbound.Value{}, written: map[string]string{},
		blID: "modbee-gateway", blKey: hex.EncodeToString(key), kick: make(chan struct{}, 1)}
}

func (s *Server) publicURL(cfg Config) string {
	if cfg.PublicURL != "" {
		return cfg.PublicURL
	}
	scheme := "http"
	if cfg.CertPem != "" {
		scheme = "https"
	}
	return scheme + "://" + s.addr
}

// Start listens on addr and serves the VTN of this config (its clients and notifications are fixed until Stop; a
// config that changes them is taken by a restart, which core does).
func (s *Server) Start(addr string, cfg Config, storePath string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.addr = l.Addr().String()
	if host, port, _ := net.SplitHostPort(s.addr); host == "::" || host == "0.0.0.0" || host == "" {
		s.addr = net.JoinHostPort("127.0.0.1", port)
	}
	clients := []auth.Client{{ID: s.blID, Secret: s.blKey, Scopes: auth.BusinessLogicScopes()}}
	for _, c := range cfg.Clients {
		scopes := auth.VENScopes()
		if c.Role == "bl" {
			scopes = auth.BusinessLogicScopes()
		}
		clients = append(clients, auth.Client{ID: c.ID, Secret: c.Secret, Scopes: scopes})
	}
	issuer, err := auth.NewIssuer(auth.IssuerConfig{Clients: clients})
	if err != nil {
		_ = l.Close()
		return err
	}
	var store storage.Store = storage.NewMemory()
	var outbox storage.Outbox
	if storePath != "" {
		file, err := storage.OpenFile(storePath, storage.FileOptions{})
		if err != nil {
			_ = l.Close()
			return fmt.Errorf("the VTN's store %s: %w", storePath, err)
		}
		store, outbox = file, file
	}
	sc := server.Config{Store: store, Validator: issuer, TokenHandler: issuer, TokenURL: s.publicURL(cfg) + "/auth/token", Logger: s.log,
		OnRequestDone: s.requestDone}
	if cfg.Webhooks {
		sc.Webhooks = webhook.NewSender(webhook.SenderConfig{AllowInsecure: cfg.InsecureWebhooks, Logger: s.log})
		sc.Outbox = outbox
	}
	if cfg.WebSocket {
		sc.WebSocket = &server.WebSocketConfig{}
	}
	vtn, err := server.New(sc)
	if err != nil {
		_ = l.Close()
		return err
	}
	s.vtn = vtn
	if cfg.CertPem != "" {
		pair, err := tls.X509KeyPair([]byte(cfg.CertPem), []byte(cfg.KeyPem))
		if err != nil {
			_ = l.Close()
			return fmt.Errorf("the VTN's certificate: %w", err)
		}
		l = tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}})
	}
	s.srv = &http.Server{Handler: s.counted(vtn), ReadHeaderTimeout: 10 * time.Second,
		ConnState: func(c net.Conn, st http.ConnState) {
			switch st {
			case http.StateNew:
				s.stats.Join(c.RemoteAddr().String(), c.RemoteAddr().String())
			case http.StateClosed, http.StateHijacked:
				s.stats.Leave(c.RemoteAddr().String())
			}
		}}
	go func() { _ = s.srv.Serve(l) }()
	scheme := "http"
	hc := &http.Client{Timeout: 10 * time.Second}
	if cfg.CertPem != "" {
		scheme = "https"
		hc.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // #nosec G402 -- this process's own listener, on loopback
	}
	local := scheme + "://" + net.JoinHostPort("127.0.0.1", portOf(s.addr))
	s.bl, err = client.NewBL(client.Config{BaseURL: local, HTTPClient: hc, Credentials: &client.Credentials{ClientID: s.blID, ClientSecret: s.blKey, TokenURL: local + "/auth/token"}})
	if err != nil {
		s.Stop()
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	s.stop, s.done = stop, make(chan struct{})
	go s.loop(ctx)
	return nil
}

func portOf(addr string) string {
	_, p, _ := net.SplitHostPort(addr)
	return p
}

// Addr is where the VTN listens (for tests).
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
		case sw.code >= 400:
			s.stats.Exception()
		}
	})
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }

// Unwrap lets the WebSocket upgrade reach the connection.
func (s *status) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Stop ends the VTN.
func (s *Server) Stop() {
	if s.onStop != nil {
		s.onStop()
	}
	if s.stop != nil {
		s.stop()
		<-s.done
	}
	if s.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
	}
	if s.vtn != nil {
		_ = s.vtn.Close()
	}
}

// SetConfig takes a new config: programs, their payloads and report tags (clients and notifications need Start).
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

// requestDone: another client changed the VTN (a VEN sent a report, or changed its VEN object): the reports are read,
// and what the gateway publishes put right, at once.
func (s *Server) requestDone(r server.RequestReport) {
	method, _, _ := strings.Cut(r.Operation, " ")
	if r.Outcome != server.OutcomeAnswered || r.Status < 200 || r.Status > 299 || r.ClientID == s.blID ||
		method == http.MethodGet || method == http.MethodHead || strings.Contains(r.Operation, "/auth/") {
		return
	}
	s.poke()
}

func (s *Server) poke() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// loop publishes the programs and their live events, and reads the reports VENs sent, when the config or a value
// changes and when another client changes the VTN; one that failed is tried again every second.
func (s *Server) loop(ctx context.Context) {
	defer close(s.done)
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		s.passes.Add(1)
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := errors.Join(s.publish(rctx), s.reports(rctx))
		cancel()
		var again <-chan time.Time
		if err != nil {
			again = retry.C
		}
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
		select {
		case <-ctx.Done():
			return
		case <-again:
		case <-s.kick:
		}
	}
}

// Extra is the VTN's own part of the status.
type Extra struct {
	Programs int    `json:"programs"`
	Events   int    `json:"events"`
	Vens     int    `json:"vens"`
	Reports  int    `json:"reports"`
	URL      string `json:"url"`
}

// Status is what the card shows.
func (s *Server) Status() map[string]any {
	v := s.stats.View()
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"clients": v.Clients, "requestsPerMinute": v.RequestsPerMinute, "requests": v.Requests, "exceptions": v.Exceptions,
		"refused": v.Refused, "lastError": v.LastError, "programs": s.count.programs, "events": s.count.events, "vens": s.count.vens,
		"reports": s.count.reports, "url": s.publicURL(s.cfg)}
}

// Fail notes an error the status shows.
func (s *Server) Fail(format string, a ...any) { s.stats.Fail(fmt.Sprintf(format, a...)) }
