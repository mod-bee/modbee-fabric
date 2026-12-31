// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// Core is what the server needs of gateway-core: its one write path (the value it read back after the write), and the
// gateway's history for the logs.
type Core interface {
	Write(ctx context.Context, tagID string, v any, client string) (northbound.Value, error)
	History(ctx context.Context, tagIDs []string, from time.Time, limit int) ([]Sample, error)
}

// Sample is one stored value of a tag.
type Sample struct {
	TagID   string `json:"tagId"`
	Time    string `json:"time"`
	Value   any    `json:"value"`
	Quality int    `json:"quality"`
}

// Server is the gateway's IEC 61850 IED: the MMS server of the model the config makes, its GOOSE and SV publishers.
type Server struct {
	core    Core
	dir     string // the server's own folder: the CID file, the setting groups' values
	port    int
	version string
	logf    func(string, ...any)
	stats   *northbound.Stats

	mu      sync.Mutex
	cfg     Config
	run     *running
	values  map[string]northbound.Value
	stale   bool
	cidName string
	peers   map[uint64]string // association → the client's address
}

// running is one model served: the library's server, its listener and publishers, the points bound to it.
type running struct {
	srv      *iec.Server
	model    *model
	byTag    map[string][]*binding
	byKey    map[string]*binding // a bound value attribute's store key (and a setting's edit key)
	journal  *iec.MemoryJournalProvider
	cancel   context.CancelFunc
	done     chan struct{}
	closers  []func()
	sgFilled map[string]bool
	groups   *groups
	goose    []string
	sv       []string
}

// pki is the TLS certificates' folder (northbound.TLSConfig): own/, trusted/certs, rejected/.
func (s *Server) pki() string {
	if s.dir == "" {
		return ""
	}
	return filepath.Join(s.dir, "pki")
}

// New is a server that answers on port once it has a config.
func New(core Core, dir string, port int, version string, logf func(string, ...any)) *Server {
	return &Server{core: core, dir: dir, port: port, version: version, logf: logf, stats: northbound.NewStats(),
		values: map[string]northbound.Value{}, peers: map[uint64]string{}}
}

func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// SetConfig builds the model of a config and serves it in place of the one before (a client connected then is
// disconnected and reconnects to the new model); the live values are carried over.
func (s *Server) SetConfig(ctx context.Context, c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	text, ied, ap := c.SCL, c.SCLIED, c.SCLAccessPoint
	if c.Source == "map" {
		var err error
		if text, err = generate(c, s.version); err != nil {
			return err
		}
		ied, ap = c.IEDName, "S1"
	}
	m, err := parseModel(text, ied, ap)
	if err != nil {
		return err
	}
	r := &running{model: m, byTag: map[string][]*binding{}, byKey: map[string]*binding{}, sgFilled: map[string]bool{}}
	var problems []error
	for _, p := range c.Points {
		b, err := m.bind(p)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		bp := &b
		r.byTag[p.TagID] = append(r.byTag[p.TagID], bp)
		r.byKey[b.value.key] = bp
		if b.seKey != "" {
			r.byKey[b.seKey] = bp
		}
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	s.mu.Lock()
	old := s.run
	s.run = nil
	s.mu.Unlock()
	if old != nil {
		old.stop() // the port is the new model's
	}
	if err := s.start(ctx, c, r); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg, s.run = c, r
	s.mu.Unlock()
	s.applyAll()
	return nil
}

// start builds the library's server for r and serves it.
func (s *Server) start(ctx context.Context, c Config, r *running) error {
	smodel, err := iec.NewServerModelFromSCL(r.model.doc, r.model.ied.Name, r.model.ap)
	if err != nil {
		return fmt.Errorf("the model: %w", err)
	}
	cid := r.model.ied.Name + ".cid"
	if err := s.writeCID(cid, r.model.text); err != nil {
		s.fail("the CID file was not written: %v", err)
	}
	r.journal = iec.NewMemoryJournalProvider(iec.WithMaxEntries(orDefault(c.JournalEntries, 1000)))
	maxConns := orDefault(c.MaxConnections, 16)
	opts := iec.ServerOptions{
		Identity:       &iec.ServerIdentity{Vendor: "ModBee", Model: c.product(), Revision: s.version},
		FileProvider:   files{cid: []byte(r.model.text)},
		Metrics:        metrics{s},
		MaxConnections: maxConns,
		WriteCheck:     s.writeCheck(r),
		MMS:            mms.ServerOptions{JournalProvider: r.journal},
	}
	if maxConns > 1 {
		opts.MMS.MaxAssociationsPerSource = max(1, maxConns/2)
	}
	if c.Password != "" {
		want := []byte(c.Password)
		opts.Authenticate = func(_ context.Context, a *mms.AuthContext) (mms.AuthResult, error) {
			return mms.AuthResult{Accept: a.Mechanism == mms.AuthMechanismACSEPassword && string(a.Password) == string(want)}, nil
		}
	}
	srv, err := iec.NewServer(smodel, opts)
	if err != nil {
		return fmt.Errorf("the server: %w", err)
	}
	r.srv = srv
	srv.EnableReports()
	srv.EnableJournals(iec.WithJournalProvider(r.journal)) // the provider is the one bounded above
	srv.EnableSettingGroups(s.settingGroups(r))
	for _, list := range r.byTag {
		for _, b := range list {
			if !b.control || b.ctl == iec.CtlModelStatusOnly {
				continue
			}
			if err := srv.RegisterControl(b.ldName, b.doRef, b.ctl, s.controlHandler(b)); err != nil {
				srv.Close()
				return fmt.Errorf("%s: %w", b.Path, err)
			}
		}
	}
	s.restoreSettingGroups(r)
	s.seedLogs(ctx, c, r)
	if err := s.startPublishers(c, r); err != nil {
		s.fail("%v", err)
	}
	prefixes, _ := allowed(c.AllowedClients)
	lnOpts := []iso.Option{}
	if c.TLS {
		// An RSA certificate: IEC 61850 TLS stacks check the length of the server's key against an RSA minimum (2048
		// bits, IEC 62351-3), which a P-256 key fails.
		tc, ts, err := northbound.TLSConfig(s.pki(), "client", "Drivers > IEC 61850 > IEC 61850 server", 2048, s.logf)
		if err != nil {
			r.stopPublishers()
			srv.Close()
			return err
		}
		// No TLS 1.3 session tickets: an IEC 61850 client on mbedtls 3.6 (libiec61850) takes the ticket that follows the
		// handshake for an error and closes the connection; a client makes a full handshake each time instead.
		tc.SessionTicketsDisabled = true
		lnOpts = append(lnOpts, iso.WithTLSConfig(tc), iso.WithSecurityEvents(func(ev iso.SecurityEvent) {
			if ev.Kind == iso.HandshakeFailed {
				s.stats.Refuse()
				ts.Refused(ev.Err)
			}
		}))
	}
	ln, err := iso.Listen(net.JoinHostPort("", strconv.Itoa(s.port)), append(lnOpts, iso.WithConnectionAuthorizer(func(_ context.Context, req iso.ConnectionRequest) error {
		if len(prefixes) == 0 {
			return nil
		}
		ap, err := netip.ParseAddrPort(req.RemoteAddr.String())
		if err == nil {
			for _, p := range prefixes {
				if p.Contains(ap.Addr().Unmap()) {
					return nil
				}
			}
		}
		s.stats.Refuse()
		s.fail("a client at %s is not in the allowed clients: refused", req.RemoteAddr)
		return errors.New("not an allowed client")
	}))...)
	if err != nil {
		r.stopPublishers()
		srv.Close()
		return fmt.Errorf("port %d: %w", s.port, err)
	}
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		if err := srv.ListenAndServe(sctx, ln); err != nil && sctx.Err() == nil && !errors.Is(err, mms.ErrServerClosed) {
			s.fail("the MMS server stopped: %v", err)
		}
	}()
	s.mu.Lock()
	s.cidName = cid
	s.mu.Unlock()
	return nil
}

// stop ends a model's server: its clients, its listener and its publishers.
func (r *running) stop() {
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.srv.Shutdown(sctx)
	r.cancel()
	<-r.done
	r.stopPublishers()
	r.srv.Close()
}

// Close stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	r := s.run
	s.run = nil
	s.mu.Unlock()
	if r != nil {
		r.stop()
	}
}

// writeCID writes the model as served into the server's folder, as the gateway's CID file.
func (s *Server) writeCID(name, text string) error {
	if s.dir == "" {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "gateway.cid.tmp")
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "gateway.cid"))
}

// SetValues takes core's live values: each bound attribute, with its quality and time, as the server's value.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	s.stale = false
	only := map[string]bool{}
	for _, v := range vals {
		s.values[v.ID] = v
		only[v.ID] = true
	}
	s.mu.Unlock()
	s.apply(only)
}

// SetStale marks every value questionable (the live values from core stopped).
func (s *Server) SetStale() {
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
	s.applyAll()
}

func (s *Server) applyAll() { s.apply(nil) }

// apply sets the bound attributes of the tags in only (nil: every tag).
func (s *Server) apply(only map[string]bool) {
	s.mu.Lock()
	r, stale := s.run, s.stale
	type upd struct {
		b *binding
		v northbound.Value
	}
	var todo []upd
	if r != nil {
		for id, list := range r.byTag {
			if only != nil && !only[id] {
				continue
			}
			v, ok := s.values[id]
			if !ok {
				continue
			}
			for _, b := range list {
				todo = append(todo, upd{b, v})
			}
		}
	}
	s.mu.Unlock()
	ctx := context.Background()
	for _, u := range todo {
		s.setBinding(ctx, r, u.b, u.v, stale)
	}
}

func (s *Server) setBinding(ctx context.Context, r *running, b *binding, v northbound.Value, stale bool) {
	if b.sg {
		s.fillSettingGroups(ctx, r, b, v)
		return
	}
	val, err := encode(b.value.bType, b.DataType, v.V)
	if err != nil && v.V != nil {
		s.fail("%s: %v", b.Path, err)
	}
	// The value, its quality and its time stamp change together: t and q go into the store first, without telling the
	// report and GOOSE engines (each SetValue tells them on its own), so the report or GOOSE message the change makes
	// carries all three. t has no trigger option (IEC 61850-7-3); the value and q are told, the one that changed first:
	// the engines keep each data set member's last state, so a whole data object told of its value first would take a
	// new q as already reported.
	store := r.srv.ValueStore()
	if b.t != nil {
		store.Set(b.t.key, stamp(v.T))
	}
	var q *mms.Value
	if b.q != nil {
		q = iec.EncodeQuality(quality(v.Q, stale))
		store.Set(b.q.key, q)
	}
	if err != nil {
		if q != nil {
			r.srv.SetValue(ctx, b.q.key, q)
		}
		return
	}
	if old := store.Get(b.value.key); old == nil || !old.Equal(val) {
		r.srv.SetValue(ctx, b.value.key, val)
		if q != nil {
			r.srv.SetValue(ctx, b.q.key, q) // a member that is q alone
		}
		return
	}
	if q != nil {
		r.srv.SetValue(ctx, b.q.key, q) // a change of the quality alone
	}
	r.srv.SetValue(ctx, b.value.key, val) // an update of the same value (data-update)
}

// client is how a write or a control is named in the gateway's audit: the client's address.
func (s *Server) client(conn *mms.ServerConn) string {
	if conn == nil {
		return "MMS client"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.peers[conn.ID()]; ok {
		return a
	}
	return "association " + strconv.FormatUint(conn.ID(), 10)
}

// writeCheck carries a client's write of a bound attribute to its tag through core's write path, and refuses it when
// core does; a setting's edit value and the model's own attributes (descriptions, configuration) are the server's.
func (s *Server) writeCheck(r *running) func(context.Context, iec.DataWrite) error {
	return func(ctx context.Context, w iec.DataWrite) error {
		b, ok := r.byKey[w.StoreKey]
		if !ok {
			return nil
		}
		if w.StoreKey == b.seKey {
			v, err := decode(w.Value, b.DataType)
			if err != nil {
				return fmt.Errorf("%w: %v", iec.ErrWriteTypeInconsistent, err)
			}
			r.noteEdit(b, v)
			return nil
		}
		if b.ReadOnly {
			return fmt.Errorf("%w: the tag %s is read only", iec.ErrWriteAccessDenied, b.Path)
		}
		v, err := decode(w.Value, b.DataType)
		if err != nil {
			return fmt.Errorf("%w: %v", iec.ErrWriteTypeInconsistent, err)
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		back, err := s.core.Write(wctx, b.TagID, v, s.client(w.Conn))
		if err != nil {
			s.fail("%s: a client's write was refused: %v", b.Path, err)
			return fmt.Errorf("%w: %v", iec.ErrWriteAccessDenied, err)
		}
		s.readBack(back)
		return nil
	}
}

// controlHandler operates a control by writing its ctlVal to the tag through core's write path; the object's status
// follows the tag's value as core reads it back. Its interlocking and synchrocheck nodes, when named, gate it.
func (s *Server) controlHandler(b *binding) iec.ControlHandler {
	h := iec.ControlHandler{
		OnOperate: func(ctx context.Context, req iec.ControlRequest) error {
			if b.ReadOnly {
				return &iec.ControlError{AddCause: iec.AddCauseNotSupported}
			}
			v, err := any(nil), error(nil)
			if p, ok := position(req.CtlVal, b.value.bType, b.DataType); ok {
				v = p
			} else if v, err = decode(req.CtlVal, b.DataType); err != nil {
				return &iec.ControlError{AddCause: iec.AddCauseInconsistentParameters, Wrapped: err}
			}
			if req.Test {
				return nil
			}
			client := s.client(mms.ServerConnFromContext(ctx))
			if id := strings.TrimSpace(string(req.Origin.OrIdent)); id != "" {
				client += " (" + id + ")"
			}
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			back, err := s.core.Write(wctx, b.TagID, v, client)
			if err != nil {
				s.fail("%s: a control was refused: %v", b.Path, err)
				return &iec.ControlError{AddCause: iec.AddCauseBlockedByProcess, Wrapped: err}
			}
			// The status takes core's read-back before the operate's response: a client that reads it right after
			// the operate reads the new value. The library lets OnOperate set values (its callbacks run without its
			// locks held).
			s.readBack(back)
			return nil
		},
	}
	if b.Interlock != "" {
		h.Interlocking = b.ldName + "/" + b.Interlock
	}
	if b.Synchrocheck != "" {
		h.Synchrocheck = b.ldName + "/" + b.Synchrocheck
		h.SynchroTimeout = 5 * time.Second
	}
	return h
}

// readBack takes the value core read back after a write as the tag's live value, so the object's status shows it
// before the live values bring it.
func (s *Server) readBack(v northbound.Value) {
	if v.ID != "" {
		s.SetValues([]northbound.Value{v})
	}
}

func (s *Server) fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.stats.Fail(msg) {
		s.logf("%s", msg)
	}
}

// Fail records an error for the status (and logs it once).
func (s *Server) Fail(format string, a ...any) { s.fail(format, a...) }

// Status is what the Settings card shows: the clients, the requests, the last error, the model served and its
// publishers.
type Status struct {
	northbound.Status
	IED     string   `json:"ied"`
	Port    int      `json:"port"`
	TLS     bool     `json:"tls"`
	CIDFile string   `json:"cidFile"`
	Points  int      `json:"points"`
	GOOSE   []string `json:"goose"`
	SV      []string `json:"sv"`
}

func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Status: s.stats.View(), Port: s.port, CIDFile: s.cidName, GOOSE: []string{}, SV: []string{}}
	if s.run != nil {
		st.IED, st.TLS = s.run.model.ied.Name, s.cfg.TLS
		for _, l := range s.run.byTag {
			st.Points += len(l)
		}
		st.GOOSE = append(st.GOOSE, s.run.goose...)
		st.SV = append(st.SV, s.run.sv...)
	}
	return st
}

// metrics counts the clients (an association established, rejected, ended) and their requests.
type metrics struct{ s *Server }

func (m metrics) ObserveRequest(e mms.RequestEvent) {
	if e.Role != mms.RoleServer {
		return
	}
	id := strconv.FormatUint(e.AssociationID, 10)
	m.s.stats.Request(id)
	if e.Err != nil {
		m.s.stats.Exception()
	}
}

func (m metrics) ObserveConnection(e mms.ConnectionEvent) {
	if e.Role != mms.RoleServer {
		return
	}
	id := strconv.FormatUint(e.AssociationID, 10)
	switch e.State {
	case mms.ConnectionEstablished:
		m.s.mu.Lock()
		m.s.peers[e.AssociationID] = e.RemoteAddr
		m.s.mu.Unlock()
		shown := e.RemoteAddr
		if h, _, err := net.SplitHostPort(e.RemoteAddr); err == nil {
			shown = h
		}
		m.s.stats.Join(id, shown)
	case mms.ConnectionRejected:
		m.s.stats.Refuse()
		if e.Err != nil {
			m.s.fail("an association from %s was refused: %v", e.RemoteAddr, e.Err)
		}
	case mms.ConnectionClosed:
		m.s.mu.Lock()
		delete(m.s.peers, e.AssociationID)
		m.s.mu.Unlock()
		m.s.stats.Leave(id)
	}
}
