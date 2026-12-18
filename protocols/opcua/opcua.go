// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package opcuadrv is the gateway's OPC UA client (otfabric's go-opcua): reads chunked to the
// server's limit, writes typed by the point's wire type, browsing with access level and data type, and native
// subscriptions (monitored items) for scan classes. Secure policies use the gateway's own client certificate, made
// once and kept in <data>/pki/opcua.
package opcuadrv

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The application the client is to servers: its name, URI and product URI, in its certificates, its sessions and its
// GDS registration. The gateway's by default; a program that is another ModBee product (the PLC's protocol program)
// sets its own with SetApplication before the first connection.
var (
	appName    = "ModBee Gateway"
	appURI     = "urn:modbee:edge-gateway"
	productURI = "urn:modbee:edge-gateway"
)

// SetApplication names the client as servers see it: name ("ModBee PLC"), its application URI and product URI. Call
// it before the first connection; certificates already made in the PKI folder keep the URI they were made with.
func SetApplication(name, uri, product string) {
	appName, appURI, productURI = name, uri, product
}

// readChunk: nodes per Read (the servers we know take at least this; the catalog's maxNodesPerRead).
const readChunk = 1000

type Protocol struct{ pkiDir string }

// New: pkiDir is where the client certificate is kept ("" = a fresh one per process).
func New(pkiDir string) *Protocol { return &Protocol{pkiDir: pkiDir} }

func (*Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "opc-ua", Label: "OPC UA", Operations: []string{"read", "write", "subscribe", "browse", "test", "discover"}}
}

// nodeIDForm is the catalog's grammar (edge-contract FIELD_PROTOCOLS opc-ua; test/address-cases.json runs both): go-opcua
// alone takes any text as a string id. A node is named by its id, or by its browse path from the Objects folder
// (path=/3:Demo/3:Pump/3:Speed: each step a namespace index and a browse name).
var nodeIDForm = regexp.MustCompile(`^(((ns=\d+|nsu=[^;]+);)?(i=\d+|s=.+|g=[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}|b=[A-Za-z0-9+/]+={0,2})|path=(/\d{1,5}:[^/]+)+)$`)

// A node id may name its namespace by URI (nsu=…): kept as written — a URI survives the server renumbering its
// namespaces — and resolved against the server's namespace array on every read, write, browse and subscription. A
// browse path is resolved once per connection. The point's options are checked here too.
func (*Protocol) Validate(it *pb.Item) (string, error) {
	if _, err := parseOptions(it.GetOptionsJson()); err != nil {
		return "", err
	}
	a := strings.TrimSpace(it.GetAddress())
	bad := fmt.Errorf("%q is not a node id or browse path (e.g. ns=3;s=Pump1.Speed, ns=2;i=1042, nsu=http://…;s=Line2, path=/3:Demo/3:Pump)", it.GetAddress())
	if !nodeIDForm.MatchString(a) {
		return "", bad
	}
	switch {
	case strings.HasPrefix(a, "path="):
		if _, err := browsePath(a); err != nil {
			return "", err
		}
		return a, nil
	case strings.HasPrefix(a, "nsu="):
		if _, err := ua.ParseNodeID("ns=0;" + strings.SplitN(a, ";", 2)[1]); err != nil {
			return "", bad
		}
		return a, nil
	}
	n, err := ua.ParseNodeID(a)
	if err != nil {
		return "", bad
	}
	return n.String(), nil
}

// browsePath is a path= address as the qualified names TranslateBrowsePathsToNodeIDs follows.
func browsePath(a string) ([]*ua.QualifiedName, error) {
	var out []*ua.QualifiedName
	for _, seg := range strings.Split(strings.TrimPrefix(a, "path=/"), "/") {
		ns, name, _ := strings.Cut(seg, ":")
		n, err := strconv.ParseUint(ns, 10, 16)
		if err != nil || name == "" {
			return nil, fmt.Errorf("browse path step %q is not ns:name", seg)
		}
		out = append(out, &ua.QualifiedName{NamespaceIndex: uint16(n), Name: name})
	}
	return out, nil
}

// nodeID is an address as the server knows it: a namespace URI resolved to its index, a browse path to its node.
func (c *conn) nodeID(ctx context.Context, address string) (*ua.NodeID, error) {
	if strings.HasPrefix(address, "path=") {
		if n, ok := c.paths.Load(address); ok {
			return n.(*ua.NodeID), nil
		}
		names, err := browsePath(address)
		if err != nil {
			return nil, err
		}
		n, err := c.c.Node(ua.NewNumericNodeID(0, id.ObjectsFolder)).TranslateBrowsePathsToNodeIDs(ctx, names)
		if err != nil {
			return nil, fmt.Errorf("browse path %s: %w", address, err)
		}
		c.paths.Store(address, n)
		return n, nil
	}
	if !strings.HasPrefix(address, "nsu=") {
		return ua.ParseNodeID(address)
	}
	if len(c.c.Namespaces()) == 0 {
		if err := c.c.UpdateNamespaces(ctx); err != nil {
			return nil, fmt.Errorf("the server's namespaces: %w", err)
		}
	}
	e, err := ua.ParseExpandedNodeID(address, c.c.Namespaces())
	if err != nil {
		return nil, err
	}
	return e.NodeID, nil
}

// clientCert is the gateway's OPC UA client application certificate: loaded from pkiDir, or made and saved there.
func (p *Protocol) clientCert() ([]byte, *rsa.PrivateKey, error) {
	return ApplicationCertificate(p.pkiDir, "client", appURI)
}

// parseRSAKey reads an RSA private key in PKCS#1 ("RSA PRIVATE KEY") or PKCS#8 ("PRIVATE KEY", what OpenSSL 3 writes).
func parseRSAKey(der []byte) (*rsa.PrivateKey, error) {
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("not an RSA private key (PKCS#1 or PKCS#8)")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("an OPC UA key is RSA")
	}
	return rk, nil
}

func pemDER(s, kind string) ([]byte, error) {
	b, _ := pem.Decode([]byte(s))
	if b == nil {
		return nil, fmt.Errorf("the %s is not PEM", kind)
	}
	return b.Bytes, nil
}

// watch turns the client's own state into the SDK's Watcher and Recoverer. A connection lost is recovered by the client
// itself (AutoReconnect): a new secure channel, the session restored or made again, the subscriptions transferred, the
// notifications sent meanwhile republished, those that cannot be recreated. Meanwhile it is lost (Recovering: the host
// shows it, keeps the subscriptions, and reads the points again once it is back); only a client that gave up (Closed,
// as after a refused connection) is a failed connection, which the host closes and dials again with its backoff.
type watch struct {
	up, closing atomic.Bool
	once        sync.Once
	failed      chan error
	mu          sync.Mutex
	lost        bool
	recov       chan error // the latest loss, or nil once back
}

func newWatch() *watch { return &watch{failed: make(chan error, 1), recov: make(chan error, 1)} }

func (w *watch) state(s opcua.ConnState) {
	if !w.up.Load() || w.closing.Load() {
		return
	}
	switch s {
	case opcua.Closed:
		w.once.Do(func() { w.failed <- errors.New("the server's connection was lost and could not be recovered") })
	case opcua.Connected:
		w.tell(nil)
	case opcua.Disconnected, opcua.Reconnecting:
		w.tell(fmt.Errorf("the server's connection was lost (%v): recovering the session and its subscriptions", s))
	}
}

// tell passes a loss (err) or a return (nil) on, when it changes; only the latest waits. It never blocks: the client
// calls state from its own goroutine.
func (w *watch) tell(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lost == (err != nil) {
		return
	}
	w.lost = err != nil
	select {
	case <-w.recov:
	default:
	}
	w.recov <- err
}

type conn struct {
	c       *opcua.Client
	cfg     Config
	lim     limits
	w       *watch
	release func()
	paths   sync.Map // browse path → *ua.NodeID
	opts    sync.Map // options JSON → *tagOptions
	local   *localValues
	events  eventSubs
}

func newConn(cl *opcua.Client, cfg Config, w *watch) *conn {
	return &conn{c: cl, cfg: cfg, w: w, release: func() {}, local: newLocalValues(), lim: limits{readChunk, readChunk, readChunk}}
}

// limits are the most operations one Read, Write or CreateMonitoredItems may carry here: the server's own
// OperationLimits (a request over one is refused whole, Bad_TooManyOperations), never more than readChunk.
type limits struct{ read, write, monitor int }

// readLimits takes the server's advertised OperationLimits, one per Read (a server limited to one node per Read
// answers that too); a limit it does not give (or gives as 0, no limit) stays readChunk.
func (c *conn) readLimits(ctx context.Context) {
	for _, l := range []struct {
		node uint32
		to   *int
	}{
		{id.ServerServerCapabilitiesOperationLimitsMaxNodesPerRead, &c.lim.read},
		{id.ServerServerCapabilitiesOperationLimitsMaxNodesPerWrite, &c.lim.write},
		{id.ServerServerCapabilitiesOperationLimitsMaxMonitoredItemsPerCall, &c.lim.monitor},
	} {
		res, err := c.c.Read(ctx, &ua.ReadRequest{TimestampsToReturn: ua.TimestampsToReturnNeither,
			NodesToRead: []*ua.ReadValueID{{NodeID: ua.NewNumericNodeID(0, l.node), AttributeID: ua.AttributeIDValue}}})
		if err != nil || len(res.Results) == 0 || res.Results[0].Status != ua.StatusOK || res.Results[0].Value == nil {
			continue
		}
		if n, ok := res.Results[0].Value.Value().(uint32); ok && n > 0 && int(n) < *l.to {
			*l.to = int(n)
		}
	}
}

func (c *conn) Failed() <-chan error { return c.w.failed }

// Recovering: the server's connection lost and being recovered by the client, and back (drv.Recoverer).
func (c *conn) Recovering() <-chan error { return c.w.recov }

func (c *conn) Close() error {
	c.w.closing.Store(true)
	defer c.release()
	return c.c.Close(context.Background())
}

// options are a point's parsed options (checked by Validate before the point reaches a read).
func (c *conn) options(it *pb.Item) *tagOptions {
	raw := it.GetOptionsJson()
	if o, ok := c.opts.Load(raw); ok {
		return o.(*tagOptions)
	}
	o, err := parseOptions(raw)
	if err != nil {
		o = &tagOptions{Mode: modeValue}
	}
	c.opts.Store(raw, o)
	return o
}

func (c *conn) Identity(ctx context.Context) (string, error) {
	ids := []uint32{id.ServerServerStatusBuildInfoManufacturerName, id.ServerServerStatusBuildInfoProductName, id.ServerServerStatusBuildInfoSoftwareVersion}
	req := &ua.ReadRequest{}
	for _, n := range ids {
		req.NodesToRead = append(req.NodesToRead, &ua.ReadValueID{NodeID: ua.NewNumericNodeID(0, n), AttributeID: ua.AttributeIDValue})
	}
	r, err := c.c.Read(ctx, req)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, dv := range r.Results {
		if dv.Status == ua.StatusOK && dv.Value != nil {
			if s := fmt.Sprint(dv.Value.Value()); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, " · "), nil
}

// quality is a StatusCode's severity (its top two bits): Good (with any sub-code, GoodClamped too), Uncertain or Bad.
func quality(s ua.StatusCode) uint32 {
	switch {
	case uint32(s)&0xC0000000 == 0:
		return drv.QualityGood
	case uint32(s)&0xC0000000 == 0x40000000: // Uncertain
		return drv.QualityLastKnown
	}
	return drv.QualityBad
}

// goValue is a variant's value as one of the forms drv.ToValue carries.
func goValue(v any) any {
	switch x := v.(type) {
	case bool, string, []byte:
		return x
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint8:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint64:
		return x
	case float32:
		return float64(x)
	case float64:
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case *ua.LocalizedText:
		if x == nil {
			return nil
		}
		return x.Text
	case *ua.NodeID:
		return x.String()
	case *ua.ExpandedNodeID:
		return x.String()
	case *ua.QualifiedName:
		return fmt.Sprintf("%d:%s", x.NamespaceIndex, x.Name)
	case ua.StatusCode:
		return uint64(x)
	case *ua.ExtensionObject:
		if x == nil {
			return nil
		}
		if x.Value == nil && len(x.RawBody) > 0 {
			// A structure of a type go-opcua does not know (its decoder has no DataTypeDefinition-driven decoding):
			// its encoding id and its binary body, so nothing is lost.
			typ := ""
			if x.TypeID != nil {
				typ = x.TypeID.String()
			}
			return map[string]any{"typeId": typ, "body": base64.StdEncoding.EncodeToString(x.RawBody)}
		}
		return x.Value // a structure the library decodes: its fields, as JSON
	case *ua.Variant:
		if x == nil {
			return nil
		}
		return goValue(x.Value())
	case []*ua.Variant:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = goValue(e)
		}
		return out
	case []*ua.LocalizedText:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = goValue(e)
		}
		return out
	}
	return v // arrays and structures: sent as JSON
}

func toValue(itemID uint32, dv *ua.DataValue) *pb.Value {
	// the source's time; without it the server's (Part 4 7.11), the client's only when the server gives neither
	ts := time.Now().UnixMilli()
	switch {
	case !dv.SourceTimestamp.IsZero():
		ts = dv.SourceTimestamp.UnixMilli()
	case !dv.ServerTimestamp.IsZero():
		ts = dv.ServerTimestamp.UnixMilli()
	}
	if dv.Value == nil || quality(dv.Status) == drv.QualityBad {
		return drv.Bad(itemID, quality(dv.Status), ts)
	}
	v := drv.ToValue(itemID, goValue(dv.Value.Value()), ts)
	v.Quality = quality(dv.Status)
	return v
}

// Read reads value points in chunks of the server's limit; an events or method point is its last event or outputs,
// a history point reads its history.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(items))
	var values []int
	for i, it := range items {
		switch o := c.options(it); o.Mode {
		case modeValue:
			values = append(values, i)
		case modeHistory:
			v, err := c.readHistory(ctx, it, o)
			if err != nil {
				return nil, err
			}
			out[i] = v
		case modeFX:
			v, err := c.readFX(ctx, it)
			if err != nil {
				return nil, err
			}
			out[i] = v
		case modeQuery:
			v, err := c.readQuery(ctx, it, o)
			if err != nil {
				return nil, err
			}
			out[i] = v
		default:
			out[i] = c.local.last(localKey(it), it.GetItemId())
		}
	}
	for start := 0; start < len(values); start += c.lim.read {
		part := values[start:min(start+c.lim.read, len(values))]
		req := &ua.ReadRequest{TimestampsToReturn: ua.TimestampsToReturnBoth}
		idx := make([]int, 0, len(part))
		for _, i := range part {
			it := items[i]
			n, err := c.nodeID(ctx, it.GetAddress())
			if err != nil {
				out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
				continue
			}
			o := c.options(it)
			req.NodesToRead = append(req.NodesToRead, &ua.ReadValueID{NodeID: n, AttributeID: o.attribute(), IndexRange: o.IndexRange})
			idx = append(idx, i)
		}
		if len(req.NodesToRead) == 0 {
			continue
		}
		r, err := c.c.Read(ctx, req)
		if err != nil {
			return nil, err
		}
		for k, dv := range r.Results {
			if k < len(idx) {
				out[idx[k]] = toValue(items[idx[k]].GetItemId(), dv)
			}
		}
	}
	for i, v := range out {
		if v == nil {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
		}
	}
	return out, nil
}

// variantFor is the value to write, typed as the point's wire type says.
func variantFor(w pb.WireType, v any) (*ua.Variant, error) {
	switch w {
	case pb.WireType_BYTES:
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("a bytes point takes bytes")
		}
		return ua.NewVariant(b)
	case pb.WireType_DATETIME:
		t, err := timeOf(v)
		if err != nil {
			return nil, err
		}
		return ua.NewVariant(t)
	}
	if w == pb.WireType_STRING {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("a string point takes text")
		}
		return ua.NewVariant(s)
	}
	b, err := drv.EncodeBE(w, v)
	if err != nil {
		return nil, err
	}
	n, err := drv.DecodeBE(w, b) // the checked value, back as int64/uint64/float64/bool
	if err != nil {
		return nil, err
	}
	switch w {
	case pb.WireType_BOOL:
		return ua.NewVariant(n.(bool))
	case pb.WireType_INT8:
		return ua.NewVariant(int8(n.(int64)))
	case pb.WireType_UINT8:
		return ua.NewVariant(uint8(n.(uint64)))
	case pb.WireType_INT16:
		return ua.NewVariant(int16(n.(int64)))
	case pb.WireType_UINT16:
		return ua.NewVariant(uint16(n.(uint64)))
	case pb.WireType_INT32:
		return ua.NewVariant(int32(n.(int64)))
	case pb.WireType_UINT32:
		return ua.NewVariant(uint32(n.(uint64)))
	case pb.WireType_INT64:
		return ua.NewVariant(n.(int64))
	case pb.WireType_UINT64:
		return ua.NewVariant(n.(uint64))
	case pb.WireType_FLOAT32:
		return ua.NewVariant(float32(n.(float64)))
	case pb.WireType_FLOAT64:
		return ua.NewVariant(n.(float64))
	}
	return nil, fmt.Errorf("cannot write a %s", w)
}

// Write writes value points in one request; a write to an events point is a command for a condition, to a method
// point a call, to a history point samples for its history.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	req := &ua.WriteRequest{}
	idx := []int{}
	for i, w := range items {
		it := w.GetItem()
		out[i] = &pb.WriteStatus{ItemId: it.GetItemId()}
		val, err := drv.FromValue(w.GetValue())
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		o := c.options(it)
		if o.Mode != modeValue {
			var err error
			switch o.Mode {
			case modeEvents:
				err = c.conditionCommand(ctx, it, o, val)
			case modeMethod:
				err = c.call(ctx, it, o, val)
			case modeHistory:
				err = c.updateHistory(ctx, it, o, val)
			case modeQuery:
				err = refused("a query point is read only")
			case modeFX:
				err = refused("an FX point is read only")
			}
			if err != nil {
				if c.connLost(err) {
					return nil, err
				}
				out[i].Error = err.Error()
			} else {
				out[i].Ok = true
			}
			continue
		}
		n, err := c.nodeID(ctx, it.GetAddress())
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		vv, err := variantFor(it.GetWireType(), val)
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		req.NodesToWrite = append(req.NodesToWrite, &ua.WriteValue{NodeID: n, AttributeID: o.attribute(), IndexRange: o.IndexRange,
			Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: vv}})
		idx = append(idx, i)
	}
	for start := 0; start < len(req.NodesToWrite); start += c.lim.write {
		end := min(start+c.lim.write, len(req.NodesToWrite))
		r, err := c.c.Write(ctx, &ua.WriteRequest{NodesToWrite: req.NodesToWrite[start:end]})
		if err != nil {
			return nil, err
		}
		for k, st := range r.Results {
			if start+k < end {
				out[idx[start+k]].Ok = st == ua.StatusOK
				if st != ua.StatusOK {
					out[idx[start+k]].Error = st.Error()
				}
			}
		}
	}
	return out, nil
}

// connLost: an error that is the connection's (the host redials) rather than a refusal of one point: the client's
// state is not Connected.
func (c *conn) connLost(err error) bool {
	return err != nil && c.c.State() != opcua.Connected
}

// refused is an error of the point itself (bad arguments, a command the gateway cannot send).
func refused(format string, a ...any) error { return fmt.Errorf(format, a...) }

// ── browse ───────────────────────────────────────────────────────────────────────────────────────────────────────

var wireOfDataType = map[uint32]pb.WireType{
	id.Boolean: pb.WireType_BOOL, id.SByte: pb.WireType_INT8, id.Byte: pb.WireType_UINT8, id.Int16: pb.WireType_INT16,
	id.UInt16: pb.WireType_UINT16, id.Int32: pb.WireType_INT32, id.UInt32: pb.WireType_UINT32, id.Int64: pb.WireType_INT64,
	id.UInt64: pb.WireType_UINT64, id.Float: pb.WireType_FLOAT32, id.Double: pb.WireType_FLOAT64, id.String: pb.WireType_STRING,
	id.DateTime: pb.WireType_DATETIME, id.ByteString: pb.WireType_BYTES,
}

func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := ua.NewNumericNodeID(0, id.ObjectsFolder)
	if req.GetFrom() != "" {
		n, err := c.nodeID(ctx, req.GetFrom())
		if err != nil {
			return err
		}
		from = n
	}
	depth := int(req.GetDepth())
	if depth <= 0 {
		depth = 1
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 5000
	}
	sent := 0
	seen := map[string]bool{}
	// An enumeration DataType names its values once for every variable of it: read once per browse.
	enums := map[string]*pb.ValueTexts{}
	var walk func(n *opcua.Node, parent string, d int) error
	walk = func(n *opcua.Node, parent string, d int) error {
		if d > depth || sent >= limit {
			return nil
		}
		kids, err := n.ReferencedNodes(ctx, id.HierarchicalReferences, ua.BrowseDirectionForward, ua.NodeClassObject|ua.NodeClassVariable, true)
		if err != nil {
			return err
		}
		for _, k := range kids {
			if sent >= limit || seen[k.ID.String()] {
				continue
			}
			seen[k.ID.String()] = true
			node, err := describe(ctx, c.c, k, parent, enums)
			if err != nil {
				continue
			}
			if err := send(node); err != nil {
				return err
			}
			sent++
			if node.GetHasChildren() {
				if err := walk(k, node.GetAddress(), d+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(c.c.Node(from), from.String(), 1)
}

// describe is one browsed node as the tag dialog offers it. `enums` holds the value texts of the enumeration DataTypes
// read so far in this browse, by DataType node id (nil: the DataType names none).
func describe(ctx context.Context, cl *opcua.Client, n *opcua.Node, parent string, enums map[string]*pb.ValueTexts) (*pb.BrowseNode, error) {
	attrs, err := n.Attributes(ctx, ua.AttributeIDBrowseName, ua.AttributeIDNodeClass, ua.AttributeIDDataType, ua.AttributeIDAccessLevel, ua.AttributeIDDescription)
	if err != nil {
		return nil, err
	}
	out := &pb.BrowseNode{Address: n.ID.String(), Parent: parent}
	if qn, ok := attrs[0].Value.Value().(*ua.QualifiedName); ok && attrs[0].Status == ua.StatusOK {
		out.Name = qn.Name
	}
	isVar := attrs[1].Status == ua.StatusOK && attrs[1].Value.Int() == int64(ua.NodeClassVariable)
	if isVar {
		dt, _ := attrs[2].Value.Value().(*ua.NodeID)
		if attrs[2].Status != ua.StatusOK {
			dt = nil
		}
		builtin := false
		if dt != nil && dt.Namespace() == 0 {
			out.WireType, builtin = wireOfDataType[dt.IntID()]
		}
		if attrs[3].Status == ua.StatusOK {
			al := ua.AccessLevelType(attrs[3].Value.Uint())
			out.Readable = al&ua.AccessLevelTypeCurrentRead != 0
			out.Writable = al&ua.AccessLevelTypeCurrentWrite != 0
		}
		out.Count = 1
		out.ValueTexts = valueTextsOf(enumProperties(ctx, cl, n))
		if out.ValueTexts == nil && dt != nil && !builtin {
			out.ValueTexts = enumDataTypeTexts(ctx, cl, dt, enums)
		}
		// An enumeration's value travels as its Int32 code (Part 6 5.2.4).
		if out.ValueTexts != nil && out.WireType == pb.WireType_WIRE_UNSPECIFIED && !builtin && dt != nil {
			out.WireType = pb.WireType_INT32
		}
	} else {
		out.HasChildren = true
	}
	if lt, ok := attrs[4].Value.Value().(*ua.LocalizedText); ok && attrs[4].Status == ua.StatusOK {
		out.Description = lt.Text
	}
	return out, nil
}

// valueTextProps are the properties a variable names its values with (Part 8: a MultiStateDiscrete's EnumStrings, a
// MultiStateValueDiscrete's EnumValues, a TwoStateDiscrete's TrueState and FalseState).
var valueTextProps = map[string]bool{"EnumStrings": true, "EnumValues": true, "TrueState": true, "FalseState": true}

// enumProperties reads the value-naming properties a node has (a variable's, or its enumeration DataType's), by browse
// name. None, or a server that does not answer, is an empty map: the point is still offered, without words for its
// values.
func enumProperties(ctx context.Context, cl *opcua.Client, n *opcua.Node) map[string]*ua.Variant {
	out := map[string]*ua.Variant{}
	refs, err := n.References(ctx, id.HasProperty, ua.BrowseDirectionForward, ua.NodeClassVariable, true)
	if err != nil {
		return out
	}
	for _, r := range refs {
		if r.BrowseName == nil || !valueTextProps[r.BrowseName.Name] || r.NodeID == nil || r.NodeID.NodeID == nil {
			continue
		}
		if v, err := cl.Node(r.NodeID.NodeID).Value(ctx); err == nil && v != nil {
			out[r.BrowseName.Name] = v
		}
	}
	return out
}

// enumDataTypeTexts is the value texts an enumeration DataType names on its own node (Part 3 8.14: an Enumeration
// subtype's EnumStrings, or its EnumValues when the codes are not 0, 1, 2…) — the usual place, since a variable of an
// enumeration type rarely repeats them as properties of its own. Read once per DataType per browse.
func enumDataTypeTexts(ctx context.Context, cl *opcua.Client, dt *ua.NodeID, enums map[string]*pb.ValueTexts) *pb.ValueTexts {
	key := dt.String()
	if t, ok := enums[key]; ok {
		return t
	}
	t := valueTextsOf(enumProperties(ctx, cl, cl.Node(dt)))
	enums[key] = t
	return t
}

// valueTextOf is one value and its words; a LocalizedText's locale names the language its text is in.
func valueTextOf(value string, lt *ua.LocalizedText) *pb.ValueText {
	if lt == nil || lt.Text == "" {
		return nil
	}
	e := &pb.ValueText{Value: value, Text: lt.Text}
	if lt.Locale != "" {
		e.Texts = map[string]string{lt.Locale: lt.Text}
	}
	return e
}

// valueTextsOf turns a variable's value-naming properties into its tag's value texts: EnumValues (value → display
// name) first, else EnumStrings (index → text), else TrueState / FalseState (1 / 0). Nil when it names none.
func valueTextsOf(props map[string]*ua.Variant) *pb.ValueTexts {
	var entries []*pb.ValueText
	add := func(e *pb.ValueText) {
		if e != nil {
			entries = append(entries, e)
		}
	}
	if v := props["EnumValues"]; v != nil {
		if list, ok := v.Value().([]*ua.ExtensionObject); ok {
			for _, x := range list {
				switch ev := x.Value.(type) {
				case *ua.EnumValueType:
					add(valueTextOf(fmt.Sprint(ev.Value), ev.DisplayName))
				case ua.EnumValueType:
					add(valueTextOf(fmt.Sprint(ev.Value), ev.DisplayName))
				}
			}
		}
	}
	if v := props["EnumStrings"]; v != nil && len(entries) == 0 {
		if list, ok := v.Value().([]*ua.LocalizedText); ok {
			for i, lt := range list {
				add(valueTextOf(fmt.Sprint(i), lt))
			}
		}
	}
	if len(entries) == 0 {
		for _, st := range []struct{ prop, value string }{{"FalseState", "0"}, {"TrueState", "1"}} {
			if v := props[st.prop]; v != nil {
				if lt, ok := v.Value().(*ua.LocalizedText); ok {
					add(valueTextOf(st.value, lt))
				}
			}
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return &pb.ValueTexts{Mode: "value", Entries: entries}
}

// timeOf is a date-time point's written value: ISO text, or milliseconds since the epoch.
func timeOf(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		t, err := time.Parse(time.RFC3339Nano, x)
		if err != nil {
			return time.Time{}, fmt.Errorf("a date-time point takes ISO text (2026-10-27T10:00:00Z)")
		}
		return t, nil
	case float64:
		return time.UnixMilli(int64(x)).UTC(), nil
	case int64:
		return time.UnixMilli(x).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("a date-time point takes ISO text or milliseconds since 1970")
}
