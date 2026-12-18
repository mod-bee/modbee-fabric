// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package opcuaserver is the gateway's northbound OPC UA server (otfabric's go-opcua): its tags under
// Objects/Gateway/<folders>/<tag>, NodeId ns=1;s=<path>, each tag's read and write roles deciding per node.
//   - Sign & Encrypt only, no anonymous access; a client signs in as a gateway user, its certificate refused until an
//     administrator trusts it.
//   - Values live from core (/api/v1/live), quality as status codes; a write goes through the gateway's audited write
//     path off the request loop. Tag changes appear within ten seconds; a user disabled, removed or given another role
//     loses their session within five. Alarms, history, methods and audit events are settings (alarms.go, history.go,
//     methods.go).
package opcuaserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
)

const (
	// NamespaceURI is the namespace of the gateway's nodes (index 1).
	NamespaceURI   = "urn:modbee:gateway"
	tagRefresh     = 10 * time.Second
	configEvery    = time.Second
	usersRefresh   = 5 * time.Second
	requestBudget  = 10 * time.Second
	minSampling    = 100.0
	resourcePath   = "/modbee"
	productURI     = "urn:modbee:gateway"
	roleViewer     = "viewer"
	roleAdmin      = "admin"
	writeKeyClient = "an OPC UA client"
)

// Config is how the agent runs the server.
type Config struct {
	Port    int
	PKI     string
	Version string
	Core    *northbound.Core
	Logf    func(string, ...any)
	// Host is the name the endpoint URL carries (this host's name when empty).
	Host string
	// Push lets a GDS manage the certificates (OPC UA Part 12): the trust list of the PKI folder is then the
	// library's, validated as the standard says, and what a GDS applies is kept in the folder.
	Push bool
}

// tag is a tag as core lists it for the server.
type tag struct {
	ID          string `json:"id"`
	Path        string `json:"path"`
	Folder      string `json:"folder"`
	Name        string `json:"name"`
	DataType    string `json:"dataType"`
	ReadOnly    bool   `json:"readOnly"`
	Description string `json:"description"`
	// History is whether the gateway keeps the tag's history itself (what HistoryRead reads).
	History bool `json:"history"`
	// ReadRoles and WriteRoles are the gateway roles that may read and write the tag.
	ReadRoles  []string `json:"readRoles"`
	WriteRoles []string `json:"writeRoles"`
}

// settings are the server's settings on its card, as core serves them (GET /config).
type settings struct {
	Version  int  `json:"version"`
	Alarms   bool `json:"alarms"`
	History  bool `json:"history"`
	Auditing bool `json:"auditing"`
	Methods  bool `json:"methods"`
	// PubSub is the PubSub publisher.
	PubSub pubsubSettings `json:"pubsub"`
}

func sameTag(a, b tag) bool {
	return a.Path == b.Path && a.DataType == b.DataType && a.ReadOnly == b.ReadOnly && a.Description == b.Description &&
		a.History == b.History && slices.Equal(a.ReadRoles, b.ReadRoles) && slices.Equal(a.WriteRoles, b.WriteRoles)
}

type live struct {
	V any
	Q int
	T int64
}

type served struct {
	tag  tag
	node *server.Node
}

// sessionUser is who a session was activated for: the user, the role they signed in with and their client.
type sessionUser struct {
	user, role, client string
}

// Server is a running OPC UA server.
type Server struct {
	cfg   Config
	srv   *server.Server
	ns    *server.NodeNameSpace
	trust *trustStore

	// mu guards the maps the library's callbacks read (access checks, values). It is never held while the library is
	// called: a node's change notifies its monitored items, whose access checks take mu.
	mu     sync.Mutex
	tags   map[string]*served // tag id → its node
	byPath map[string]*served // tag path (its NodeId's identifier) → its node
	values map[string]*live

	// spaceMu orders the changes of the address space (tags, folders, methods); no callback takes it.
	spaceMu sync.Mutex
	folders map[string]*server.Node // folder path → its node ("" is Gateway)
	methods *methodNodes

	authMu   sync.Mutex
	signedIn map[string]string       // user → the role core gave at their last sign-in
	sessions map[string]*sessionUser // SessionId → who
	clients  map[string]string       // SessionId → the client's application name, from CreateSession

	setMu sync.Mutex
	set   settings

	condMu     sync.Mutex
	conditions map[string]*condition // tagId/ruleId → its condition
	acks       uint64                // the clients' acknowledgements core took, counted (condMu)

	pubMu sync.Mutex
	pub   *publisher
	// pubErr is why the publisher the settings ask for could not start (it is tried again each second); empty: none.
	pubErr string
	// pubShown is the publisher's state core was last told, and when.
	pubShown   PubSubStatus
	pubShownAt time.Time
	// pubSendErrors is the publisher's failed sends at the last look.
	pubSendErrors uint64
}

func (s *Server) settings() settings {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.set
}

// New builds the server (not yet listening).
func New(cfg Config) (*Server, error) {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	host := cfg.Host
	if host == "" {
		host, _ = os.Hostname()
	}
	der, key, err := opcuadrv.ApplicationCertificate(filepath.Join(cfg.PKI, "own"), "server", "urn:"+host+":modbee:gateway")
	if err != nil {
		return nil, fmt.Errorf("the server's certificate: %w", err)
	}
	s := &Server{
		cfg: cfg, trust: &trustStore{pki: cfg.PKI, logf: cfg.Logf},
		tags: map[string]*served{}, byPath: map[string]*served{}, folders: map[string]*server.Node{}, values: map[string]*live{},
		signedIn: map[string]string{}, sessions: map[string]*sessionUser{}, clients: map[string]string{},
		conditions: map[string]*condition{},
	}
	opts := []server.Option{
		server.EndPoint(host, cfg.Port),
		server.ListenOn(fmt.Sprintf("0.0.0.0:%d", cfg.Port)),
		server.Certificate(der), server.PrivateKey(key),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
		server.WithUsernameValidator(s.signIn),
		server.WithRoleMapper(s.rolesOf),
		server.WithAccessController(access{s}),
		server.WithSessionObserver(&observer{s: s}),
		server.ServerName("ModBee Gateway"),
		server.ManufacturerName("ModBee"),
		server.ProductName("ModBee Gateway"),
		server.SoftwareVersion(cfg.Version),
	}
	if cfg.Push {
		opts = append(opts, server.WithPushManagement(server.PushManagement{
			TrustList: s.trust.trustList(), Store: pkiStore{s},
			// After ResetToServerDefaults the server has what it started with again and runs on once the client has
			// had its answer.
			OnReset: func() {
				time.Sleep(10 * time.Second)
				s.srv.SetServerState(server.ServerStateChange{State: ua.ServerStateRunning})
			},
		}))
	} else {
		opts = append(opts, server.WithClientCertificateValidator(s.trust.validate))
	}
	for _, p := range []string{ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep, ua.SecurityPolicyURIAes256Sha256RsaPss} {
		opts = append(opts, server.EnableSecurity(p, ua.MessageSecurityModeSignAndEncrypt))
	}
	s.srv, err = server.New(opts...)
	if err != nil {
		return nil, err
	}
	s.ns = server.NewNodeNameSpace(s.srv, NamespaceURI)
	// Gateway hangs under the standard Objects folder (ns=0;i=85), where clients browse; the namespace's own
	// Objects node (ns=1;i=85) is not linked from it, so it goes.
	s.ns.DeleteNode(ua.NewNumericNodeID(s.ns.ID(), id.ObjectsFolder))
	gw := server.NewFolderNode(ua.NewStringNodeID(s.ns.ID(), "Gateway"), "Gateway")
	s.ns.AddNode(gw)
	objects := s.srv.Node(ua.NewNumericNodeID(0, id.ObjectsFolder))
	if objects == nil {
		return nil, errors.New("the server has no Objects folder")
	}
	objects.AddRef(gw, id.Organizes, true)
	s.folders[""] = gw
	s.srv.SetHistorian(&history{s: s})
	return s, nil
}

// Namespace is the index of the gateway's namespace.
func (s *Server) Namespace() uint16 { return s.ns.ID() }

// Start takes the settings and the tags from core and listens.
func (s *Server) Start(ctx context.Context) error {
	if err := s.syncSettings(ctx); err != nil {
		return fmt.Errorf("the settings from gateway-core: %w", err)
	}
	if err := s.syncTags(ctx); err != nil {
		return fmt.Errorf("the tags from gateway-core: %w", err)
	}
	if err := s.srv.Start(ctx); err != nil {
		return err
	}
	return nil
}

// Run serves until ctx ends: live values, tag changes, and the users each session may still be for.
func (s *Server) Run(ctx context.Context) {
	go s.cfg.Core.Live(ctx, s.takeValues, func(up bool) {
		if !up {
			s.cfg.Logf("the live values from gateway-core stopped; reconnecting")
			s.stale()
		}
	})
	tags := time.NewTicker(tagRefresh)
	users := time.NewTicker(usersRefresh)
	config := time.NewTicker(configEvery)
	defer tags.Stop()
	defer users.Stop()
	defer config.Stop()
	if err := s.syncAlarms(ctx); err != nil && ctx.Err() == nil {
		s.cfg.Logf("alarms: %v", err)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-config.C:
			if err := s.syncSettings(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("settings: %v", err)
			}
			if err := s.syncTrustList(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("the trust list: %v", err)
			}
			if err := s.syncAlarms(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("alarms: %v", err)
			}
			s.reportPubSub(ctx)
		case <-tags.C:
			if err := s.syncTags(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("tags: %v", err)
			}
		case <-users.C:
			if err := s.syncUsers(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logf("users: %v", err)
			}
		}
	}
}

// Close stops the publisher and listening, and ends every session.
func (s *Server) Close() error {
	s.stopPublisher()
	return s.srv.Close()
}

// EndpointURL is the URL clients connect to.
func (s *Server) EndpointURL() string {
	if eps := s.srv.Endpoints(); len(eps) > 0 {
		return eps[0].EndpointURL
	}
	return ""
}

// Port is the port the server listens on (the one the system chose for port 0).
func (s *Server) Port() int { return s.srv.Port() }

// TagCount is how many tags are served.
func (s *Server) TagCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tags)
}

// ── the address space ──────────────────────────────────────────────────────────────────────────────────────────

func (s *Server) syncTags(ctx context.Context) error {
	var list []tag
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := s.cfg.Core.Call(cctx, http.MethodGet, "/tags", nil, &list); err != nil {
		return err
	}
	s.spaceMu.Lock()
	defer s.spaceMu.Unlock()
	// A tag whose node goes loses its alarms' conditions first; the next alarm sync makes them on its new node.
	var gone []*served
	var add []tag
	s.mu.Lock()
	seen := make(map[string]bool, len(list))
	for _, t := range list {
		seen[t.ID] = true
		had := s.tags[t.ID]
		if had != nil && sameTag(had.tag, t) {
			continue
		}
		if had != nil {
			gone = append(gone, had)
		}
		add = append(add, t)
	}
	for tid, had := range s.tags {
		if !seen[tid] {
			gone = append(gone, had)
		}
	}
	s.mu.Unlock()
	if len(gone) > 0 {
		ids := make([]*ua.NodeID, len(gone))
		for i, had := range gone {
			ids[i] = had.node.ID()
		}
		s.dropConditionsOf(ids)
	}
	// A node leaves the address space before its tag's roles leave the access checks, and a tag's roles are there
	// before its node is.
	for _, had := range gone {
		s.ns.DeleteNode(had.node.ID())
		s.mu.Lock()
		if s.tags[had.tag.ID] == had {
			delete(s.tags, had.tag.ID)
		}
		if s.byPath[had.tag.Path] == had {
			delete(s.byPath, had.tag.Path)
		}
		s.mu.Unlock()
	}
	history := s.settings().History
	for _, t := range add {
		st := &served{tag: t, node: s.tagNode(t, history)}
		s.mu.Lock()
		s.tags[t.ID] = st
		s.byPath[t.Path] = st
		s.mu.Unlock()
		s.ns.AddNode(st.node)
		s.folder(t.Folder).AddRef(st.node, id.HasComponent, true)
	}
	return nil
}

// syncSettings takes the card's settings when their version moves on: audit events at once, the history of every tag,
// alarms at the next alarm sync, the methods.
func (s *Server) syncSettings(ctx context.Context) error {
	var next settings
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := s.cfg.Core.Call(cctx, http.MethodGet, "/config", nil, &next); err != nil {
		return err
	}
	s.setMu.Lock()
	before := s.set
	s.set = next
	s.setMu.Unlock()
	if before.Version == next.Version && before.Version != 0 {
		return nil
	}
	s.srv.SetAuditing(next.Auditing)
	if before.History != next.History {
		s.mu.Lock()
		all := make([]*served, 0, len(s.tags))
		for _, t := range s.tags {
			all = append(all, t)
		}
		s.mu.Unlock()
		for _, t := range all {
			setHistorizing(t.node, t.tag, next.History)
		}
	}
	s.setMethods(next.Methods)
	s.setPublisher(ctx, next.PubSub)
	s.cfg.Logf("settings %d taken (alarms %s, history %s, audit events %s, methods %s)", next.Version, onOff(next.Alarms), onOff(next.History), onOff(next.Auditing), onOff(next.Methods))
	return nil
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// setHistorizing is whether a tag's variable serves its history: the gateway keeps it and history is on.
func setHistorizing(n *server.Node, t tag, on bool) {
	h := on && t.History
	access := ua.AccessLevelTypeCurrentRead
	if !t.ReadOnly {
		access |= ua.AccessLevelTypeCurrentWrite
	}
	if h {
		access |= ua.AccessLevelTypeHistoryRead
	}
	n.SetAttribute(ua.AttributeIDHistorizing, server.DataValueFromValue(h))
	n.SetAttribute(ua.AttributeIDAccessLevel, server.DataValueFromValue(uint8(access)))
	n.SetAttribute(ua.AttributeIDUserAccessLevel, server.DataValueFromValue(uint8(access)))
}

// folder is the node of a folder path, made with its parents when missing. The caller holds spaceMu.
func (s *Server) folder(path string) *server.Node {
	if f, ok := s.folders[path]; ok {
		return f
	}
	parent, name := "", path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		parent, name = path[:i], path[i+1:]
	}
	p := s.folder(parent)
	f := server.NewFolderNode(ua.NewStringNodeID(s.ns.ID(), path+"/"), name)
	s.ns.AddNode(f)
	p.AddRef(f, id.Organizes, true)
	s.folders[path] = f
	return f
}

// tagNode is a tag's variable, not yet in the address space.
func (s *Server) tagNode(t tag, history bool) *server.Node {
	tid, dataType := t.ID, t.DataType
	n := server.NewVariableNode(ua.NewStringNodeID(s.ns.ID(), t.Path), t.Name, func() *ua.DataValue { return s.read(tid, dataType) })
	n.SetAttribute(ua.AttributeIDDataType, server.DataValueFromValue(ua.NewNumericExpandedNodeID(0, dataTypeOf(t.DataType))))
	n.SetAttribute(ua.AttributeIDValueRank, server.DataValueFromValue(int32(-1)))
	setHistorizing(n, t, history)
	n.SetAttribute(ua.AttributeIDMinimumSamplingInterval, server.DataValueFromValue(minSampling))
	if t.Description != "" {
		n.SetDescription(t.Description, "")
	}
	if !t.ReadOnly {
		n.SetValueWriter(func(ctx context.Context, w *server.ValueWrite) ua.StatusCode { return s.write(ctx, t, w) })
	}
	return n
}

func (s *Server) read(tagID, dataType string) *ua.DataValue {
	s.mu.Lock()
	l := s.values[tagID]
	s.mu.Unlock()
	return dataValueOf(dataType, l)
}

// stale: core's live values stopped. Each good value is held as Uncertain_LastUsableValue ("whatever was updating
// this value has stopped doing so", OPC UA StatusCodes), with its value and time, until core sends it again (its first
// message after reconnecting holds every tag's value); the subscriptions and the published data sets are told.
func (s *Server) stale() {
	var ids []string
	var changed []*ua.NodeID
	s.mu.Lock()
	for id, l := range s.values {
		if statusOf(l.Q) != ua.StatusGood {
			continue
		}
		s.values[id] = &live{V: l.V, Q: qualityLastUsable, T: l.T}
		ids = append(ids, id)
		if t := s.tags[id]; t != nil {
			changed = append(changed, t.node.ID())
		}
	}
	s.mu.Unlock()
	s.publish(ids)
	for _, nid := range changed {
		s.srv.ChangeNotification(nid)
	}
}

// takeValues keeps the live values and tells the subscriptions of each tag that changed.
func (s *Server) takeValues(vals []northbound.Value) {
	changed := make([]*ua.NodeID, 0, len(vals))
	ids := make([]string, 0, len(vals))
	s.mu.Lock()
	for _, v := range vals {
		s.values[v.ID] = &live{V: v.V, Q: v.Q, T: v.T}
		ids = append(ids, v.ID)
		if t := s.tags[v.ID]; t != nil {
			changed = append(changed, t.node.ID())
		}
	}
	s.mu.Unlock()
	s.publish(ids)
	for _, nid := range changed {
		s.srv.ChangeNotification(nid)
	}
}

// ── writes ─────────────────────────────────────────────────────────────────────────────────────────────────────

func (s *Server) write(ctx context.Context, t tag, w *server.ValueWrite) ua.StatusCode {
	who := s.sessionOf(w.Session)
	if who == nil || who.role == roleViewer {
		return ua.StatusBadUserAccessDenied
	}
	if w.Value == nil {
		return ua.StatusBadTypeMismatch
	}
	// A Good StatusCode (asyncua sends one with every write) is what the write path gives a written value anyway;
	// another status or a timestamp has nowhere to go, which OPC UA answers with Bad_WriteNotSupported.
	if w.Value.EncodingMask&ua.DataValueStatusCode != 0 && w.Value.Status != ua.StatusOK {
		return ua.StatusBadWriteNotSupported
	}
	if w.Value.EncodingMask&(ua.DataValueSourceTimestamp|ua.DataValueServerTimestamp|ua.DataValueSourcePicoseconds|ua.DataValueServerPicoseconds) != 0 {
		return ua.StatusBadWriteNotSupported
	}
	v, ok := fromVariant(t.DataType, w.Value.Value)
	if !ok {
		return ua.StatusBadTypeMismatch
	}
	var out struct {
		Value   any `json:"value"`
		Quality int `json:"quality"`
	}
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := s.cfg.Core.Call(cctx, http.MethodPost, "/write", map[string]any{"tagId": t.ID, "value": v, "user": who.user, "client": who.client}, &out)
	var ce *northbound.Error
	switch {
	case err == nil:
	case errors.As(err, &ce) && ce.Status == http.StatusBadRequest:
		return ua.StatusBadOutOfRange
	case errors.As(err, &ce) && ce.Status == http.StatusForbidden:
		return ua.StatusBadUserAccessDenied
	case errors.As(err, &ce) && ce.Status == http.StatusNotFound:
		return ua.StatusBadNodeIDUnknown
	default:
		s.cfg.Logf("the write of %s by %s failed: %v", t.Path, who.user, err)
		return ua.StatusBadCommunicationError
	}
	s.takeValues([]northbound.Value{{ID: t.ID, V: out.Value, Q: out.Quality, T: time.Now().UnixMilli()}})
	return ua.StatusOK
}

// ── users and sessions ─────────────────────────────────────────────────────────────────────────────────────────

// signIn is the server's UsernameValidator: the user signs in as a gateway user.
func (s *Server) signIn(username, password string) error {
	var r struct {
		OK   bool   `json:"ok"`
		Role string `json:"role"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestBudget)
	defer cancel()
	if err := s.cfg.Core.Call(ctx, http.MethodPost, "/auth", map[string]string{"username": username, "password": password}, &r); err != nil || !r.OK {
		return ua.StatusBadUserAccessDenied
	}
	s.authMu.Lock()
	s.signedIn[username] = r.Role
	s.authMu.Unlock()
	return nil
}

// rolesOf is the server's RoleMapper: a viewer observes, an engineer or admin also operates, and an admin is the
// security administrator who receives the audit events.
func (s *Server) rolesOf(token ua.IdentityToken) []*ua.NodeID {
	u, ok := token.(*ua.UserNameIdentityToken)
	if !ok {
		return []*ua.NodeID{ua.RoleAnonymous.NodeID()}
	}
	s.authMu.Lock()
	role := s.signedIn[u.UserName]
	s.authMu.Unlock()
	roles := []*ua.NodeID{ua.RoleAuthenticatedUser.NodeID(), ua.RoleObserver.NodeID()}
	if role != "" && role != roleViewer {
		roles = append(roles, ua.RoleOperator.NodeID())
	}
	if role == roleAdmin {
		roles = append(roles, ua.RoleSecurityAdmin.NodeID())
	}
	return roles
}

func (s *Server) sessionOf(h *server.Session) *sessionUser {
	if h == nil || h.ID() == nil {
		return nil
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	return s.sessions[h.ID().String()]
}

// syncUsers ends the sessions of users who were disabled, removed or given another role: they sign in again.
func (s *Server) syncUsers(ctx context.Context) error {
	var users []struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	if err := s.cfg.Core.Call(cctx, http.MethodGet, "/users", nil, &users); err != nil {
		return err
	}
	active := make(map[string]string, len(users))
	for _, u := range users {
		active[u.Username] = u.Role
	}
	type end struct {
		id   *ua.NodeID
		user string
		now  string
	}
	var ends []end
	s.authMu.Lock()
	for sid, su := range s.sessions {
		if now, ok := active[su.user]; !ok || now != su.role {
			nid, err := ua.ParseNodeID(sid)
			if err == nil {
				ends = append(ends, end{nid, su.user, now})
			}
		}
	}
	for name, role := range s.signedIn {
		if active[name] != role {
			delete(s.signedIn, name)
		}
	}
	s.authMu.Unlock()
	for _, e := range ends {
		why := "disabled or removed"
		if e.now != "" {
			why = "now " + e.now
		}
		s.cfg.Logf("ended the session of %s: %s", e.user, why)
		_ = s.srv.CloseSession(e.id)
	}
	return nil
}

// observer keeps who each session is.
type observer struct {
	server.BaseSessionObserver
	s *Server
}

func (o *observer) OnSessionActivated(info server.SessionInfo) {
	client := writeKeyClient
	if info.Client != nil && info.Client.ApplicationName != nil && info.Client.ApplicationName.Text != "" {
		client = info.Client.ApplicationName.Text
	}
	o.s.authMu.Lock()
	defer o.s.authMu.Unlock()
	o.s.sessions[info.ID.String()] = &sessionUser{user: info.User, role: o.s.signedIn[info.User], client: client}
}

func (o *observer) OnSessionClosed(info server.SessionInfo, _ server.SessionCloseReason) {
	o.s.authMu.Lock()
	defer o.s.authMu.Unlock()
	delete(o.s.sessions, info.ID.String())
}

// access lets a signed-in user browse and read what their role may read, and write what their role may write: the
// tag's read and write roles, per node (core checks a write's roles again). Every other node is the library's.
type access struct{ s *Server }

// tagOf is the served tag of a node, or nil for a node that is not a tag's variable.
func (s *Server) tagOf(nid *ua.NodeID) *tag {
	if nid == nil || nid.Namespace() != s.ns.ID() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.byPath[nid.StringID()]; t != nil {
		tt := t.tag
		return &tt
	}
	return nil
}

func (a access) roleOf(sess *server.Session) string {
	if su := a.s.sessionOf(sess); su != nil {
		return su.role
	}
	return ""
}

func (a access) mayRead(sess *server.Session, nid *ua.NodeID) ua.StatusCode {
	t := a.s.tagOf(nid)
	if t == nil || slices.Contains(t.ReadRoles, a.roleOf(sess)) {
		return ua.StatusOK
	}
	return ua.StatusBadUserAccessDenied
}

func (a access) CheckRead(_ context.Context, sess *server.Session, nid *ua.NodeID) ua.StatusCode {
	return a.mayRead(sess, nid)
}

func (a access) CheckBrowse(_ context.Context, sess *server.Session, nid *ua.NodeID) ua.StatusCode {
	return a.mayRead(sess, nid)
}

func (access) CheckCall(context.Context, *server.Session, *ua.NodeID) ua.StatusCode {
	return ua.StatusOK
}

func (a access) CheckWrite(_ context.Context, sess *server.Session, nid *ua.NodeID) ua.StatusCode {
	role := a.roleOf(sess)
	if role == roleViewer || role == "" {
		return ua.StatusBadUserAccessDenied
	}
	if t := a.s.tagOf(nid); t != nil && !slices.Contains(t.WriteRoles, role) {
		return ua.StatusBadUserAccessDenied
	}
	return ua.StatusOK
}

// CheckReadHistory: the history of a tag the role may read, when the gateway keeps it and history is on.
func (a access) CheckReadHistory(_ context.Context, sess *server.Session, nid *ua.NodeID) ua.StatusCode {
	if st := a.mayRead(sess, nid); st != ua.StatusOK {
		return st
	}
	return ua.StatusOK
}

// CheckUpdateHistory: the gateway's history is what its tags read; no client changes it.
func (access) CheckUpdateHistory(context.Context, *server.Session, *ua.NodeID, ua.PermissionType) ua.StatusCode {
	return ua.StatusBadUserAccessDenied
}

// Serve is the server as the agent runs it: the settings and the tags first (it waits for core), then it listens
// until ctx ends. It returns an error when core refuses it or it cannot listen.
func Serve(ctx context.Context, cfg Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	for {
		err := s.syncSettings(ctx)
		if err == nil {
			err = s.syncTags(ctx)
		}
		if err == nil {
			break
		}
		var ce *northbound.Error
		if errors.As(err, &ce) {
			return fmt.Errorf("the settings and tags from gateway-core: %w", err)
		}
		cfg.Logf("waiting for gateway-core: %v", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	if err := s.srv.Start(ctx); err != nil {
		return fmt.Errorf("cannot listen on port %d: %w", cfg.Port, err)
	}
	cfg.Logf("OPC UA server on %s (%d tags); a client's certificate is trusted on the gateway first", s.EndpointURL(), s.TagCount())
	s.Run(ctx)
	return s.Close()
}
