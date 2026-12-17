// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/server"
)

// An endpoint is one central system: a WebSocket listener the charging stations connect to, and what each station
// has said. Every connection of the gateway with the same listen address shares it (the open link, Test and Browse
// each dial), so a station's session and its values outlive any one of them. It stops when no connection has held it
// for lingerFor: the host dials again after a failed dial (a central system with no station connected), and the
// stations must find the port open meanwhile.
type endpoint struct {
	cfg  *Config
	sig  string
	addr string
	ln   net.Listener
	srv  *server.Server

	refs   int
	linger *time.Timer

	mu       sync.Mutex
	stations map[string]*station
	// up is closed (and replaced) whenever a connected station sends its first message.
	up    chan struct{}
	conns map[*conn]bool
	// serveErr is why the listener stopped, once it has.
	serveErr error
	// reports collects 2.x NotifyReport answers by requestId (browse of the device model).
	reports map[int]chan doc
	// txSeq numbers the transactions this central system starts (OCPP 1.6 has the central system name them).
	txSeq int64
}

const lingerFor = time.Minute

var registry = struct {
	sync.Mutex
	m map[string]*endpoint
}{m: map[string]*endpoint{}}

// acquire is the central system for these settings: the running one, or a new one listening.
func acquire(cfg *Config) (*endpoint, error) {
	addr, sig := cfg.listenAddress(), cfg.signature()
	registry.Lock()
	defer registry.Unlock()
	if ep := registry.m[addr]; ep != nil {
		if ep.sig == sig && ep.alive() {
			ep.refs++
			if ep.linger != nil {
				ep.linger.Stop()
				ep.linger = nil
			}
			return ep, nil
		}
		if ep.refs > 0 && ep.alive() {
			return nil, fmt.Errorf("port %d is already this gateway's OCPP central system, with other settings", cfg.Port)
		}
		delete(registry.m, addr)
		ep.close()
	}
	ep, err := listen(cfg, addr, sig)
	if err != nil {
		return nil, err
	}
	ep.refs = 1
	registry.m[addr] = ep
	return ep, nil
}

// release gives the central system back; the last one out leaves it running for lingerFor.
func (ep *endpoint) release() {
	registry.Lock()
	defer registry.Unlock()
	ep.refs--
	if ep.refs > 0 {
		return
	}
	ep.linger = time.AfterFunc(lingerFor, func() {
		registry.Lock()
		defer registry.Unlock()
		if ep.refs == 0 && registry.m[ep.addr] == ep {
			delete(registry.m, ep.addr)
			ep.close()
		}
	})
}

func listen(cfg *Config, addr, sig string) (*endpoint, error) {
	ep := &endpoint{cfg: cfg, sig: sig, addr: addr, stations: map[string]*station{}, up: make(chan struct{}), conns: map[*conn]bool{},
		reports: map[int]chan doc{}, txSeq: time.Now().Unix() % 1_000_000_000}
	opts := []server.Option{
		server.WithSessionHandler(ep.connected, ep.disconnected),
		server.WithResponseTimeout(cfg.timeout()),
		server.WithPingInterval(30 * time.Second),
	}
	for _, v := range Versions {
		opts = append(opts, server.WithHandler(v, &dispatcher{ep: ep}))
	}
	switch cfg.Security {
	case "none":
		opts = append(opts, server.WithAuthenticator(server.AuthenticatorFunc(func(_ context.Context, r server.ConnectRequest) error {
			if !cfg.admits(r.StationID) {
				return server.ErrUnknownStation
			}
			return nil
		})))
	case "basic", "tls":
		opts = append(opts, server.WithAuthenticator(server.BasicAuth(func(_ context.Context, id string) (string, bool) {
			return cfg.Password, cfg.admits(id)
		})))
	case "mtls":
		certs := server.CertificateAuth()
		opts = append(opts, server.WithAuthenticator(server.AuthenticatorFunc(func(ctx context.Context, r server.ConnectRequest) error {
			if !cfg.admits(r.StationID) {
				return server.ErrUnknownStation
			}
			return certs.Authenticate(ctx, r)
		})))
	}
	if cfg.tlsOn() {
		t, err := cfg.tlsConfig()
		if err != nil {
			return nil, err
		}
		opts = append(opts, server.WithTLS(t))
	}
	srv, err := server.New(opts...)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("the central system cannot listen on %s: %w", addr, err)
	}
	ep.srv, ep.ln = srv, ln
	go func() {
		err := srv.Serve(ln)
		ep.mu.Lock()
		if err == nil || errors.Is(err, ocpp.ErrClosed) {
			err = errors.New("the central system stopped")
		}
		ep.serveErr = err
		conns := ep.connList()
		ep.mu.Unlock()
		for _, c := range conns {
			c.fail(fmt.Errorf("the central system on %s stopped: %w", addr, err))
		}
	}()
	return ep, nil
}

func (ep *endpoint) alive() bool {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.serveErr == nil
}

func (ep *endpoint) close() {
	if ep.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := ep.srv.Shutdown(ctx); err != nil {
			_ = ep.srv.Close()
		}
	}
}

func (ep *endpoint) connList() []*conn {
	out := make([]*conn, 0, len(ep.conns))
	for c := range ep.conns {
		out = append(out, c)
	}
	return out
}

// station is the station with this identity, made when first named (by a connection or by an address read).
func (ep *endpoint) station(id string) *station {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.stationLocked(id)
}

func (ep *endpoint) stationLocked(id string) *station {
	st := ep.stations[id]
	if st == nil {
		st = newStation(ep, id)
		ep.stations[id] = st
	}
	return st
}

// known is the station with this identity if one has ever connected.
func (ep *endpoint) known(id string) *station {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.stations[id]
}

// connectedStations are the stations connected now, by identity.
func (ep *endpoint) connectedStations() []*station {
	ep.mu.Lock()
	all := make([]*station, 0, len(ep.stations))
	for _, st := range ep.stations {
		all = append(all, st)
	}
	ep.mu.Unlock()
	out := all[:0]
	for _, st := range all {
		if st.peer() != nil {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (ep *endpoint) connected(s *server.Session) {
	ep.station(s.ID()).attach(s)
}

// talking: a connected station has sent its first message (the link is up once one has).
func (ep *endpoint) talking() {
	ep.mu.Lock()
	close(ep.up)
	ep.up = make(chan struct{})
	ep.mu.Unlock()
}

func (ep *endpoint) disconnected(s *server.Session, err error) {
	if errors.Is(err, server.ErrReplaced) {
		return // the station connected again: its new session is attached already
	}
	st := ep.known(s.ID())
	if st == nil || !st.detach(s, err) {
		return
	}
	if len(ep.connectedStations()) > 0 {
		return
	}
	why := fmt.Sprintf("no charging station is connected to %s: %s left", ep.addr, s.ID())
	if err != nil {
		why += " (" + err.Error() + ")"
	}
	ep.mu.Lock()
	conns := ep.connList()
	ep.mu.Unlock()
	for _, c := range conns {
		c.fail(errors.New(why))
	}
}

// waitForStation returns once a station is connected, or says why none is.
func (ep *endpoint) waitForStation(ctx context.Context, wait time.Duration) error {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		ep.mu.Lock()
		up, serveErr := ep.up, ep.serveErr
		ep.mu.Unlock()
		if serveErr != nil {
			return serveErr
		}
		for _, st := range ep.connectedStations() {
			if st.talking() {
				return nil
			}
		}
		select {
		case <-up:
		case <-deadline.C:
			return fmt.Errorf("listening on %s (%s://<gateway>:%d/ocpp/<station identity>); no charging station is connected and talking", ep.addr, ep.scheme(), ep.cfg.Port)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (ep *endpoint) scheme() string {
	if ep.cfg.tlsOn() {
		return "wss"
	}
	return "ws"
}

// nextTransaction is a new OCPP 1.6 transaction id.
func (ep *endpoint) nextTransaction() int64 {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	ep.txSeq++
	return ep.txSeq
}

// awaitReport registers a NotifyReport collector for requestID.
func (ep *endpoint) awaitReport(requestID int) (<-chan doc, func()) {
	ch := make(chan doc, 64)
	ep.mu.Lock()
	ep.reports[requestID] = ch
	ep.mu.Unlock()
	return ch, func() {
		ep.mu.Lock()
		delete(ep.reports, requestID)
		ep.mu.Unlock()
	}
}

func (ep *endpoint) report(requestID int, d doc) {
	ep.mu.Lock()
	ch := ep.reports[requestID]
	ep.mu.Unlock()
	if ch != nil {
		select {
		case ch <- d:
		default:
		}
	}
}
