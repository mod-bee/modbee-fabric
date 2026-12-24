// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	opcuadrv "github.com/mod-bee/modbee-fabric/protocols/opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
)

// The OPC UA server of the controller (protocol opcua-server): the program's variables of its list, each a variable
// node whose NodeId is the variable's path as declared (ns=<urn:modbee:plc:variables>;s=Main.Pump1.Speed), so a
// client's tags stay the same from one build to the next. Folders follow the path, under a folder of the controller's
// name in Objects. A read is the newest value the runtime handed over (all from one run of the node's task); a write
// goes into the program before the task's next run, where the list allows it and the client's rights do. Who may sign in,
// with what, and which certificates are trusted: opcua_access.go.
func init() { plc.Register("opcua-server", func(env plc.Env) plc.Role { return &uaServer{env: env} }) }

const (
	uaNamespace  = "urn:modbee:plc:variables"
	uaAppURI     = "urn:modbee:plc"
	uaRestartGap = 2 * time.Second
)

type uaServerSettings struct {
	Port           int    `json:"port"`
	Name           string `json:"name"`
	Security       string `json:"security"` // encrypted, both, none
	Anonymous      bool   `json:"anonymous"`
	AnonymousWrite bool   `json:"anonymousWrite"`
	PlainPasswords bool   `json:"plainPasswords"` // users may sign in over an unencrypted connection
	Clients        string `json:"clients"`        // any, listed: the certificates of encrypted connections
	MinSamplingMs  int    `json:"minSamplingMs"`
}

func (s uaServerSettings) encrypted() bool { return s.Security != "none" }

// unencrypted: such connections are offered, and somebody could sign in over one.
func (s uaServerSettings) unencrypted() bool {
	return s.Security != "encrypted" && (s.Anonymous || s.PlainPasswords)
}

type uaServerRow struct {
	Variable *plc.Var `json:"variable"`
	Access   string   `json:"access"`
	Comment  string   `json:"comment"`
}

// uaVar is a variable node of the address space.
type uaVar struct {
	v        plc.Var
	writable bool
	comment  string
	node     *server.Node
}

type uaServer struct {
	env plc.Env

	mu             sync.Mutex // what the library's goroutines read
	set            uaServerSettings
	vars           []*uaVar
	byV            map[int][]*uaVar
	reads          uint64
	writes         uint64
	why            string
	skipped        []string
	users          map[string]*uaUser
	sessions       map[string]*uaSession
	rejected       []*uaRejected // seen last: at the end
	cert           []byte        // the server's own
	closing        chan struct{} // closed when the server stops: nobody waits for an answer any more
	signInsRefused uint64
	failures       int // wrong sign-ins of late
	failedAt       time.Time
	logFrom        time.Time
	logged         int
	saving         *time.Timer // of the rejected certificates
	savedAt        time.Time
	saveMu         sync.Mutex     // one write at a time; taken before mu
	live           *server.Server // the server while it runs (s.srv, for the readers of mu)

	// space orders the server's start, stop and address-space changes (Apply, and the retry of a server whose port
	// was taken); the library's callbacks never take it.
	space   sync.Mutex
	srv     *server.Server
	ns      *server.NodeNameSpace
	root    *server.Node
	folders map[string]*server.Node
	retry   context.CancelFunc
}

func (s *uaServer) Apply(ctx context.Context, n *plc.Node) error {
	set := uaServerSettings{Port: 4840, Name: "ModBee PLC", Security: "encrypted", Clients: "any", MinSamplingMs: 50}
	if err := n.SettingsInto(&set); err != nil {
		return err
	}
	if set.Name == "" {
		set.Name = "ModBee PLC"
	}
	if set.MinSamplingMs <= 0 {
		set.MinSamplingMs = 50
	}
	var rows []uaServerRow
	if err := n.Rows("variables", &rows); err != nil {
		return err
	}
	var users []uaUserRow
	var trusted []uaTrustedRow
	if err := errors.Join(n.Rows("users", &users), n.Rows("trusted", &trusted)); err != nil {
		return err
	}
	trust, unread := uaTrustList(trusted)
	var vars []*uaVar
	var skipped []string
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Variable == nil {
			continue
		}
		if uaTypeOf(r.Variable.Type) == 0 {
			skipped = append(skipped, r.Variable.Name)
			continue
		}
		if seen[r.Variable.Name] {
			continue
		}
		seen[r.Variable.Name] = true
		vars = append(vars, &uaVar{v: *r.Variable, writable: r.Access == "readwrite", comment: r.Comment})
	}

	s.space.Lock()
	defer s.space.Unlock()
	if s.retry != nil {
		s.retry()
		s.retry = nil
	}
	s.mu.Lock()
	first := s.sessions == nil
	if first {
		s.sessions = map[string]*uaSession{}
		s.loadRejected()
	}
	old := s.set
	s.set = set
	s.skipped = skipped
	s.mu.Unlock()
	s.takeUsers(users)
	s.forget(func(id string) bool {
		return slices.ContainsFunc(trust.TrustedCertificates, func(der []byte) bool { return fingerprintOf(der) == id })
	})
	if !set.encrypted() && !set.unencrypted() {
		s.stop()
		err := errors.New("nobody could sign in, so the server does not run: an unencrypted connection takes no passwords, and clients without a user are not allowed")
		s.mu.Lock()
		s.why = err.Error()
		s.mu.Unlock()
		return err
	}
	old.AnonymousWrite = set.AnonymousWrite // looked up at each write
	restart := s.srv == nil || old != set
	if !restart && set.Clients == "listed" {
		// ends the connections of clients that are not trusted any more
		if err := s.srv.SetClientTrustList(trust); err != nil {
			return fmt.Errorf("the trusted certificates: %w", err)
		}
	}
	if restart {
		s.stop()
		if err := s.start(ctx, set, trust); err != nil {
			s.mu.Lock()
			s.why = err.Error()
			s.mu.Unlock()
			// tried again until it starts (a port another program holds for a while) or the next configuration
			rctx, cancel := context.WithCancel(ctx)
			s.retry = cancel
			go s.again(rctx, set, trust, vars)
			return err
		}
	} else {
		s.removeNodes()
	}
	s.addNodes(vars, set)
	s.mu.Lock()
	s.why = ""
	s.mu.Unlock()
	var problems []error
	if len(unread) > 0 {
		problems = append(problems, fmt.Errorf("trusted certificates that cannot be read: %s", strings.Join(unread, ", ")))
	}
	if len(skipped) > 0 {
		problems = append(problems, fmt.Errorf("not offered (no OPC UA type for them): %s", strings.Join(skipped, ", ")))
	}
	return errors.Join(problems...)
}

func (s *uaServer) again(ctx context.Context, set uaServerSettings, trust *ua.TrustListDataType, vars []*uaVar) {
	t := time.NewTicker(uaRestartGap)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.space.Lock()
		if ctx.Err() != nil {
			s.space.Unlock()
			return
		}
		err := s.start(ctx, set, trust)
		if err == nil {
			s.addNodes(vars, set)
		}
		s.mu.Lock()
		if err != nil {
			s.why = err.Error()
		} else {
			s.why = ""
		}
		s.mu.Unlock()
		s.space.Unlock()
		if err == nil {
			return
		}
	}
}

func (s *uaServer) start(ctx context.Context, set uaServerSettings, trust *ua.TrustListDataType) error {
	host, _ := os.Hostname()
	if host == "" {
		host = "localhost"
	}
	opts := []server.Option{
		server.EndPoint(host, set.Port),
		server.ListenOn(fmt.Sprintf("0.0.0.0:%d", set.Port)),
		server.ServerName(set.Name),
		server.ManufacturerName("ModBee"),
		server.ProductName("ModBee PLC"),
		server.WithAccessController(uaAccess{s}),
		server.WithSessionObserver(uaObserver{s: s}),
		server.WithHandshakeRate(uaHandshakes, uaHandshakeBurst),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
		server.WithUsernameValidator(s.signIn),
	}
	if set.Anonymous {
		opts = append(opts, server.EnableAuthMode(ua.UserTokenTypeAnonymous))
	}
	if set.unencrypted() {
		opts = append(opts, server.InsecureNoSecurity())
		if set.PlainPasswords {
			opts = append(opts, server.AllowUsernameOnNone())
		}
	}
	if set.Clients == "listed" {
		// revocation lists have no place in the project: a certificate is withdrawn by taking its row out
		opts = append(opts, server.WithClientTrustList(trust), server.WithTrustListValidation(
			ua.TrustListValidationOptionsSuppressRevocationStatusUnknown|ua.TrustListValidationOptionsSuppressIssuerRevocationStatusUnknown),
			// many tools (openssl req -x509) mark a client's own certificate as a CA's: a person trusted this very one,
			// and it vouches for no other
			server.WithClientCertificateCAFlag(server.CAFlagAccept))
	} else {
		opts = append(opts, server.WithInsecureAcceptUntrustedClientCertificates())
	}
	var cert []byte
	if set.encrypted() {
		dir := s.env.Dir()
		if dir == "" {
			return fmt.Errorf("no folder for the server's certificate")
		}
		der, key, err := opcuadrv.ApplicationCertificate(filepath.Join(dir, "pki"), "server", uaAppURI)
		if err != nil {
			return fmt.Errorf("the server's certificate: %w", err)
		}
		cert = der
		opts = append(opts, server.Certificate(der), server.PrivateKey(key))
		for _, p := range []string{ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep, ua.SecurityPolicyURIAes256Sha256RsaPss} {
			opts = append(opts, server.EnableSecurity(p, ua.MessageSecurityModeSign), server.EnableSecurity(p, ua.MessageSecurityModeSignAndEncrypt))
		}
	} else {
		opts = append(opts, server.ApplicationURI(uaAppURI))
	}
	srv, err := server.New(opts...)
	if err != nil {
		return err
	}
	ns := server.NewNodeNameSpace(srv, uaNamespace)
	// the controller's folder hangs under the standard Objects folder (ns=0;i=85), where clients browse; the
	// namespace's own Objects node is linked from nowhere, so it goes
	ns.DeleteNode(ua.NewNumericNodeID(ns.ID(), id.ObjectsFolder))
	root := server.NewFolderNode(ua.NewStringNodeID(ns.ID(), set.Name), set.Name)
	ns.AddNode(root)
	objects := srv.Node(ua.NewNumericNodeID(0, id.ObjectsFolder))
	if objects == nil {
		return fmt.Errorf("the server has no Objects folder")
	}
	objects.AddRef(root, id.Organizes, true)
	if err := srv.Start(ctx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("not started on port %d: %w", set.Port, err)
	}
	s.srv, s.ns, s.root = srv, ns, root
	s.folders = map[string]*server.Node{"": root}
	s.mu.Lock()
	s.live, s.cert, s.closing = srv, cert, make(chan struct{})
	s.mu.Unlock()
	s.env.Logf("OPC UA server on port %d (%s)", set.Port, set.Security)
	return nil
}

func (s *uaServer) stop() {
	if s.srv == nil {
		return
	}
	s.mu.Lock()
	s.vars, s.byV, s.live = nil, nil, nil
	close(s.closing)
	s.mu.Unlock()
	_ = s.srv.Close()
	s.mu.Lock()
	clear(s.sessions)
	s.mu.Unlock()
	s.srv, s.ns, s.root, s.folders = nil, nil, nil, nil
}

// folder is the node of a path's folder ("Main.Pump1"), made with its parents when missing; its NodeId is the path
// with a "/" after it, as the open62541 server had.
func (s *uaServer) folder(path string) *server.Node {
	if f, ok := s.folders[path]; ok {
		return f
	}
	parent, name := "", path
	if i := strings.LastIndex(path, "."); i >= 0 {
		parent, name = path[:i], path[i+1:]
	}
	p := s.folder(parent)
	f := server.NewFolderNode(ua.NewStringNodeID(s.ns.ID(), path+"/"), name)
	s.ns.AddNode(f)
	p.AddRef(f, id.Organizes, true)
	s.folders[path] = f
	return f
}

func (s *uaServer) addNodes(vars []*uaVar, set uaServerSettings) {
	byV := map[int][]*uaVar{}
	for _, x := range vars {
		parent, leaf := "", x.v.Name
		if i := strings.LastIndex(x.v.Name, "."); i >= 0 {
			parent, leaf = x.v.Name[:i], x.v.Name[i+1:]
		}
		v := x
		n := server.NewVariableNode(ua.NewStringNodeID(s.ns.ID(), x.v.Name), leaf, func() *ua.DataValue { return s.read(v) })
		n.SetAttribute(ua.AttributeIDDataType, server.DataValueFromValue(ua.NewNumericExpandedNodeID(0, uaTypeOf(x.v.Type))))
		n.SetAttribute(ua.AttributeIDValueRank, server.DataValueFromValue(int32(-1)))
		n.SetAttribute(ua.AttributeIDMinimumSamplingInterval, server.DataValueFromValue(float64(set.MinSamplingMs)))
		level := ua.AccessLevelTypeCurrentRead
		if x.writable {
			level |= ua.AccessLevelTypeCurrentWrite
			n.SetValueWriter(func(ctx context.Context, w *server.ValueWrite) ua.StatusCode { return s.write(v, w) })
		}
		n.SetAttribute(ua.AttributeIDAccessLevel, server.DataValueFromValue(uint8(level)))
		n.SetAttribute(ua.AttributeIDUserAccessLevel, server.DataValueFromValue(uint8(level)))
		if x.comment != "" {
			n.SetDescription(x.comment, "")
		}
		s.ns.AddNode(n)
		s.folder(parent).AddRef(n, id.Organizes, true)
		x.node = n
		byV[x.v.V] = append(byV[x.v.V], x)
	}
	s.mu.Lock()
	s.vars, s.byV = vars, byV
	s.mu.Unlock()
}

// removeNodes takes the variables and their folders out of the address space (the controller's folder stays).
func (s *uaServer) removeNodes() {
	s.mu.Lock()
	vars := s.vars
	s.vars, s.byV = nil, nil
	s.mu.Unlock()
	for _, x := range vars {
		s.ns.DeleteNode(x.node.ID())
	}
	for path, f := range s.folders {
		if path != "" {
			s.ns.DeleteNode(f.ID())
		}
	}
	s.folders = map[string]*server.Node{"": s.root}
}

func (s *uaServer) read(x *uaVar) *ua.DataValue {
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	val, ok := s.env.Value(x.v.V)
	if !ok {
		return &ua.DataValue{EncodingMask: ua.DataValueStatusCode, Status: ua.StatusBadWaitingForInitialData}
	}
	v := uaVariantOf(x.v.Type, val)
	if v == nil {
		return &ua.DataValue{EncodingMask: ua.DataValueStatusCode, Status: ua.StatusBadInternalError}
	}
	return &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueSourceTimestamp, Value: v, SourceTimestamp: time.Now()}
}

func (s *uaServer) write(x *uaVar, w *server.ValueWrite) ua.StatusCode {
	if w.Value == nil || w.Value.Value == nil {
		return ua.StatusBadTypeMismatch
	}
	if w.Value.EncodingMask&ua.DataValueStatusCode != 0 && w.Value.Status != ua.StatusOK {
		return ua.StatusBadWriteNotSupported
	}
	if w.Value.EncodingMask&(ua.DataValueSourceTimestamp|ua.DataValueServerTimestamp|ua.DataValueSourcePicoseconds|ua.DataValueServerPicoseconds) != 0 {
		return ua.StatusBadWriteNotSupported
	}
	v := w.Value.Value.Value()
	if !uaSameType(x.v.Type, v) {
		return ua.StatusBadTypeMismatch
	}
	if err := s.env.Write(x.v.V, v); err != nil {
		return ua.StatusBadOutOfRange
	}
	s.count(&s.writes)
	return ua.StatusOK
}

func (s *uaServer) count(c *uint64) {
	s.mu.Lock()
	*c++
	s.mu.Unlock()
}

func (s *uaServer) Changed(vals []plc.Value) {
	s.mu.Lock()
	var nodes []*ua.NodeID
	for _, v := range vals {
		for _, x := range s.byV[v.Var] {
			nodes = append(nodes, x.node.ID())
		}
	}
	srv := s.live
	s.mu.Unlock()
	if srv == nil {
		return
	}
	for _, n := range nodes {
		srv.ChangeNotification(n)
	}
}

func (s *uaServer) Status() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := map[string]any{"running": s.live != nil, "port": s.set.Port, "security": s.set.Security, "variables": len(s.vars),
		"reads": s.reads, "writes": s.writes}
	s.accessStatusLocked(st)
	if s.why != "" {
		st["why"] = s.why
	}
	if len(s.skipped) > 0 {
		st["skipped"] = s.skipped
	}
	return st
}

func (s *uaServer) Close() {
	s.space.Lock()
	defer s.space.Unlock()
	if s.retry != nil {
		s.retry()
		s.retry = nil
	}
	s.stop()
	s.mu.Lock()
	unsaved := s.saving != nil
	s.mu.Unlock()
	if unsaved {
		s.saveRejected()
	}
}

// uaTypeOf is the OPC UA DataType of an IEC type (0: none). A TIME is a Duration in milliseconds, as a Double.
func uaTypeOf(t plc.Type) uint32 {
	switch t {
	case plc.BOOL:
		return id.Boolean
	case plc.SINT:
		return id.SByte
	case plc.USINT, plc.BYTE:
		return id.Byte
	case plc.INT:
		return id.Int16
	case plc.UINT, plc.WORD:
		return id.UInt16
	case plc.DINT:
		return id.Int32
	case plc.UDINT, plc.DWORD:
		return id.UInt32
	case plc.LINT:
		return id.Int64
	case plc.ULINT, plc.LWORD:
		return id.UInt64
	case plc.REAL:
		return id.Float
	case plc.LREAL, plc.TIME:
		return id.Double
	case plc.STR:
		return id.String
	}
	return 0
}

// uaVariantOf is a program's value (plc.Decode's Go types) as its OPC UA type.
func uaVariantOf(t plc.Type, v any) *ua.Variant {
	var x any
	switch val := v.(type) {
	case bool:
		x = val
	case int64:
		switch t {
		case plc.SINT:
			x = int8(val)
		case plc.INT:
			x = int16(val)
		case plc.DINT:
			x = int32(val)
		default:
			x = val
		}
	case uint64:
		switch t {
		case plc.USINT, plc.BYTE:
			x = uint8(val)
		case plc.UINT, plc.WORD:
			x = uint16(val)
		case plc.UDINT, plc.DWORD:
			x = uint32(val)
		default:
			x = val
		}
	case float64:
		if t == plc.REAL {
			x = float32(val)
		} else {
			x = val
		}
	case time.Duration:
		x = float64(val) / 1e6
	case string:
		x = val
	default:
		return nil
	}
	vt, err := ua.NewVariant(x)
	if err != nil {
		return nil
	}
	return vt
}

// uaSameType is whether a written value is of the variable's OPC UA type.
func uaSameType(t plc.Type, v any) bool {
	switch v.(type) {
	case bool:
		return t == plc.BOOL
	case int8:
		return t == plc.SINT
	case uint8:
		return t == plc.USINT || t == plc.BYTE
	case int16:
		return t == plc.INT
	case uint16:
		return t == plc.UINT || t == plc.WORD
	case int32:
		return t == plc.DINT
	case uint32:
		return t == plc.UDINT || t == plc.DWORD
	case int64:
		return t == plc.LINT
	case uint64:
		return t == plc.ULINT || t == plc.LWORD
	case float32:
		return t == plc.REAL
	case float64:
		return t == plc.LREAL || t == plc.TIME
	case string:
		return t == plc.STR
	}
	return false
}
