// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/pubsub"
	"github.com/otfabric/go-opcua/pubsub/sks"
	"github.com/otfabric/go-opcua/pubsub/transport"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// PubSub is the gateway as an OPC UA PubSub subscriber (Part 14): no session with a server, it takes the DataSets
// publishers send over UDP (multicast or unicast), raw Ethernet, an MQTT broker or an AMQP broker, as UADP or JSON
// NetworkMessages, signed and encrypted with keys from a Security Key Service when the group is secured. A point is
// one field of one DataSetWriter's DataSet, or a PubSub Action the gateway calls as a Requestor (actions.go).
type PubSub struct{ p *Protocol }

// NewPubSub: the SKS session (secured groups) uses the OPC UA client's certificates in pkiDir.
func NewPubSub(pkiDir string) *PubSub { return &PubSub{p: New(pkiDir)} }

type PubSubConfig struct {
	// Address: opc.udp://224.0.0.22:4840, opc.eth://01-00-5e-00-00-01, mqtt(s)://broker, amqp(s)://broker.
	Address string `json:"address"`
	// Interface is the network interface of an Ethernet (or multicast UDP) connection.
	Interface string `json:"interface"`
	// Mapping of a broker connection: "uadp" or "json" (UDP and Ethernet are always UADP).
	Mapping string `json:"mapping"`
	// Queues are the broker topics (MQTT) or addresses (AMQP) to take messages from, one per line.
	Queues   string `json:"queues"`
	Username string `json:"username"`
	Password string `json:"password"`
	// MessageReceiveTimeoutMs: how long the publishers may be silent (default 5000). The link is up once a DataSet is
	// heard and fails when a reader hears nothing this long (publishers send keep-alives between their DataSets).
	MessageReceiveTimeoutMs int `json:"messageReceiveTimeoutMs"`
	// SecurityMode "None", "Sign" or "SignAndEncrypt": the group's keys come from the Security Key Service at
	// SKSEndpointURL for SecurityGroupID.
	SecurityMode    string `json:"securityMode"`
	SecurityGroupID string `json:"securityGroupId"`
	SKSEndpointURL  string `json:"sksEndpointUrl"`
	SKSUsername     string `json:"sksUsername"`
	SKSPassword     string `json:"sksPassword"`
	// PublisherID is the gateway's own PublisherId on this connection: the RequestorId of the Actions it calls.
	PublisherID string `json:"publisherId"`
	// Role "subscriber" (the default) takes DataSets: the link is up once one is heard. "requestor" only calls Actions:
	// the link is up once its transport is open (on a broker, the channel its requests go through), down when it fails.
	Role string `json:"role"`
}

func (c *PubSubConfig) requestor() any {
	if strings.TrimSpace(c.PublisherID) == "" {
		return "modbee-gateway"
	}
	return publisherOf(strings.TrimSpace(c.PublisherID))
}

func (*PubSub) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "opc-ua-pubsub", Label: "OPC UA PubSub", Operations: []string{"read", "write", "subscribe", "browse", "test"}}
}

// fieldAddress: publisher/writerGroup/dataSetWriter/field; * for any publisher, group or writer; a field by name
// or by its position (#0 is the first).
var fieldAddress = regexp.MustCompile(`^([^/]+)/(\*|6553[0-5]|655[0-2]\d|65[0-4]\d{2}|6[0-4]\d{3}|[1-5]\d{4}|\d{1,4})/(\*|6553[0-5]|655[0-2]\d|65[0-4]\d{2}|6[0-4]\d{3}|[1-5]\d{4}|\d{1,4})/(#\d+|[^#].*)$`)

type fieldRef struct {
	pub           string
	group, writer int // -1: any
	name          string
	index         int // -1: by name
}

func parseField(a string) (*fieldRef, error) {
	m := fieldAddress.FindStringSubmatch(strings.TrimSpace(a))
	if m == nil {
		return nil, fmt.Errorf("%q is not a PubSub field (publisher/writerGroup/dataSetWriter/field, e.g. 100/1/1/Temperature, */*/3/#0)", a)
	}
	num := func(s string) int {
		if s == "*" {
			return -1
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	f := &fieldRef{pub: m[1], group: num(m[2]), writer: num(m[3]), name: m[4], index: -1}
	if strings.HasPrefix(f.name, "#") {
		f.index, _ = strconv.Atoi(f.name[1:])
	}
	return f, nil
}

func (f *fieldRef) matches(ds *pubsub.ReceivedDataSet) (*ua.DataValue, bool) {
	if f.pub != "*" && f.pub != ds.PublisherID.String() {
		return nil, false
	}
	if (f.group >= 0 && f.group != int(ds.WriterGroupID)) || (f.writer >= 0 && f.writer != int(ds.DataSetWriterID)) {
		return nil, false
	}
	for _, fl := range ds.Fields {
		if (f.index >= 0 && fl.Index == f.index) || (f.index < 0 && fl.Name == f.name) {
			return fl.Value, fl.Value != nil
		}
	}
	return nil, false
}

func (*PubSub) Validate(it *pb.Item) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(it.GetAddress()), "action:") {
		if _, err := parseAction(it); err != nil {
			return "", err
		}
		return strings.TrimSpace(it.GetAddress()), nil
	}
	if _, err := parseField(it.GetAddress()); err != nil {
		return "", err
	}
	return strings.TrimSpace(it.GetAddress()), nil
}

func (c *PubSubConfig) connection() (*ua.PubSubConnectionDataType, error) {
	u, err := url.Parse(c.Address)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the address %q is not a URL (opc.udp://, opc.eth://, mqtt://, mqtts://, amqp://, amqps://)", c.Address)
	}
	mapping := pubsub.MappingUADP
	if c.Mapping == "json" {
		mapping = pubsub.MappingJSON
	}
	switch u.Scheme {
	case "opc.udp":
		return pubsub.UDPConnection("gateway", c.Address, c.requestor()), nil
	case "opc.eth":
		if c.Interface == "" {
			return nil, errors.New("an Ethernet connection names its network interface")
		}
		return pubsub.EthernetConnection("gateway", c.Address, c.Interface, c.requestor()), nil
	case "mqtt", "mqtts":
		return pubsub.SetMQTTVersion(pubsub.MQTTConnection("gateway", c.Address, c.requestor(), mapping), pubsub.MQTTVersionBestAvailable), nil
	case "amqp", "amqps":
		return pubsub.AMQPConnection("gateway", c.Address, c.requestor(), mapping), nil
	}
	return nil, fmt.Errorf("the address %q is not opc.udp://, opc.eth://, mqtt(s):// or amqp(s)://", c.Address)
}

func (p *PubSub) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c PubSubConfig
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	if c.Interface != "" && conn.Address != nil {
		if a, ok := conn.Address.Value.(*ua.NetworkAddressURLDataType); ok {
			a.NetworkInterface = c.Interface
		}
	}
	broker := conn.TransportProfileURI != transport.ProfileUDPUADP && conn.TransportProfileURI != transport.ProfileEthUADP
	requestor := c.Role == "requestor"
	if c.Role != "" && c.Role != "subscriber" && !requestor {
		return nil, fmt.Errorf("role %q: subscriber or requestor", c.Role)
	}
	var readers []*ua.DataSetReaderDataType
	switch {
	case requestor:
	case broker:
		for _, q := range strings.FieldsFunc(c.Queues, func(r rune) bool { return r == '\n' || r == ',' }) {
			if q = strings.TrimSpace(q); q != "" {
				readers = append(readers, pubsub.SetReaderQueue(pubsub.DataSetReader(q, nil, 0, 0, nil), q, ""))
			}
		}
		if len(readers) == 0 {
			return nil, errors.New("a broker connection names the topics (queues) its DataSets are published to")
		}
	default:
		readers = append(readers, pubsub.DataSetReader("all", nil, 0, 0, nil))
	}
	silence := time.Duration(c.MessageReceiveTimeoutMs) * time.Millisecond
	if silence <= 0 {
		silence = 5 * time.Second
	}
	for _, r := range readers {
		r.MessageReceiveTimeout = float64(silence.Milliseconds())
	}
	group := pubsub.ReaderGroup("gateway", readers...)
	var opts []pubsub.Option
	var keys *sks.KeySource
	fail := func(err error) (drv.Conn, error) {
		if keys != nil {
			_ = keys.Close()
		}
		return nil, err
	}
	if c.SecurityMode == "Sign" || c.SecurityMode == "SignAndEncrypt" {
		if c.SecurityGroupID == "" || c.SKSEndpointURL == "" {
			return nil, errors.New("a secured group names its SecurityGroupId and the Security Key Service that holds its keys")
		}
		mode := ua.MessageSecurityModeSign
		if c.SecurityMode == "SignAndEncrypt" {
			mode = ua.MessageSecurityModeSignAndEncrypt
		}
		group = pubsub.Secure(group, mode, c.SecurityGroupID)
		for _, r := range readers {
			r.SecurityMode, r.SecurityGroupID = mode, c.SecurityGroupID
		}
		ks, err := sks.NewKeySource(ctx, sks.Config{SecurityGroupID: c.SecurityGroupID, Dial: p.sksDial(&c)})
		if err != nil {
			return nil, fmt.Errorf("the keys of security group %s: %w", c.SecurityGroupID, err)
		}
		keys = ks
		opts = append(opts, pubsub.WithKeySource(c.SecurityGroupID, ks))
	}
	pc := &pubsubConn{cfg: c, keys: keys, local: newLocalValues(), actions: actions{meta: map[string]*pubsub.ActionMetaData{}}, last: map[string]*ua.DataValue{}, seen: map[string]*seenWriter{}, subs: map[int]*pubsubSub{},
		failed: make(chan error, 1), heard: make(chan struct{}), silence: silence}
	opts = append(opts, pubsub.WithDataSetHandler(pc.received), pubsub.WithEventHandler(pc.event(silence)), pubsub.WithTransportConfig(func(_ *ua.PubSubConnectionDataType, tc *transport.Config) {
		tc.Username, tc.Password = c.Username, c.Password
		if strings.HasSuffix(strings.SplitN(c.Address, ":", 2)[0], "s") {
			tc.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
	}))
	if len(readers) > 0 {
		pubsub.AttachReaderGroups(conn, group)
	}
	ps, err := pubsub.New(pubsub.NewConfiguration(nil, conn), opts...)
	if err != nil {
		return fail(err)
	}
	// The runtime lives as long as the connection, not the dial's context.
	if err := ps.Start(context.WithoutCancel(ctx)); err != nil {
		return fail(err)
	}
	pc.ps = ps
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := ps.Ready(rctx); err != nil {
		_ = pc.Close()
		if why, ok := pc.transportErr.Load().(string); ok {
			return nil, fmt.Errorf("the PubSub transport at %s: %s", c.Address, why)
		}
		return nil, fmt.Errorf("the PubSub transport at %s: %w", c.Address, err)
	}
	if requestor {
		return pc, nil // its request channel is open
	}
	// Up once a publisher is heard: a subscriber that hears nothing has no link to show as up.
	select {
	case <-pc.heard:
	case <-time.After(silence):
		_ = pc.Close()
		return nil, fmt.Errorf("no DataSet heard at %s in %v", c.Address, silence)
	case <-ctx.Done():
		_ = pc.Close()
		return nil, ctx.Err()
	}
	return pc, nil
}

// event fails the link when a reader goes to Error (silent past its MessageReceiveTimeout) or the connection does
// (its transport lost: a broker gone).
func (c *pubsubConn) event(silence time.Duration) func(pubsub.Event) {
	return func(e pubsub.Event) {
		if e.Type != pubsub.EventStateChanged || e.Component.State != ua.PubSubStateError {
			return
		}
		why := fmt.Sprintf("no DataSet heard for %v", silence)
		if e.Component.Kind == pubsub.KindConnection {
			why = "the PubSub transport failed"
			if e.Err != nil {
				why += ": " + e.Err.Error()
				if errors.Is(e.Err, syscall.EPERM) && strings.HasPrefix(c.cfg.Address, "opc.eth") {
					why += " (raw Ethernet needs CAP_NET_RAW, which the gateway gives its OPC UA driver: on Linux its service holds it, in Docker add cap_add NET_RAW)"
				}
			}
			c.transportErr.Store(why)
		} else if e.Component.Kind != pubsub.KindDataSetReader {
			return
		}
		c.failOnce.Do(func() { c.failed <- errors.New(why) })
	}
}

// sksDial opens the session with the Security Key Service: signed and encrypted, as the SKS hands out keys only so.
func (p *PubSub) sksDial(c *PubSubConfig) func(ctx context.Context) (*opcua.Client, error) {
	return func(ctx context.Context) (*opcua.Client, error) {
		cfg := map[string]any{"endpointUrl": c.SKSEndpointURL, "securityPolicy": "Basic256Sha256", "securityMode": "SignAndEncrypt"}
		if c.SKSUsername != "" {
			cfg["auth"], cfg["username"], cfg["password"] = "username", c.SKSUsername, c.SKSPassword
		}
		b, _ := json.Marshal(cfg)
		cn, err := p.p.Dial(ctx, string(b))
		if err != nil {
			return nil, err
		}
		return cn.(*conn).c, nil
	}
}

type seenWriter struct {
	pub           string
	group, writer uint16
	fields        []string
	// heard is when it last sent; quiet: not for the MessageReceiveTimeout, its timer saw (each message re-arms it).
	heard time.Time
	quiet bool
	timer *time.Timer
}

type pubsubSub struct {
	items  []*pb.Item
	refs   []*fieldRef
	report func([]*pb.Value)
	// from is the writer each point's last value came from, and last that value.
	from []string
	last []*ua.DataValue
}

type pubsubConn struct {
	cfg      PubSubConfig
	ps       *pubsub.PubSub
	keys     *sks.KeySource
	local    *localValues
	actions  actions
	mu       sync.Mutex
	last     map[string]*ua.DataValue // address → last value
	seen     map[string]*seenWriter
	subs     map[int]*pubsubSub
	nextID   int
	silence  time.Duration // the MessageReceiveTimeout: a writer silent this long has its fields' values the last known
	failed   chan error
	failOnce sync.Once
	// transportErr: why the transport last failed, for a dial that does not get it open.
	transportErr atomic.Value
	heard        chan struct{}
	heardOne     sync.Once
}

func writerKey(ds *pubsub.ReceivedDataSet) string {
	return fmt.Sprintf("%s/%d/%d", ds.PublisherID.String(), ds.WriterGroupID, ds.DataSetWriterID)
}

func (c *pubsubConn) received(ds *pubsub.ReceivedDataSet) {
	// Heard once what it carried is kept: a dial that returns on it finds the writer and its fields.
	defer c.heardOne.Do(func() { close(c.heard) })
	c.mu.Lock()
	key := writerKey(ds)
	w := c.seen[key]
	if w == nil {
		w = &seenWriter{pub: ds.PublisherID.String(), group: ds.WriterGroupID, writer: ds.DataSetWriterID}
		c.seen[key] = w
		w.timer = time.AfterFunc(c.silence, func() { c.silent(key) })
	} else {
		w.timer.Reset(c.silence)
	}
	w.heard, w.quiet = time.Now(), false
	w.fields = w.fields[:0]
	for _, f := range ds.Fields {
		name := f.Name
		if name == "" {
			name = fmt.Sprintf("#%d", f.Index)
		}
		w.fields = append(w.fields, name)
	}
	type out struct {
		r    func([]*pb.Value)
		vals []*pb.Value
	}
	var outs []out
	for _, s := range c.subs {
		var vals []*pb.Value
		for i, ref := range s.refs {
			if ref == nil {
				continue
			}
			if dv, ok := ref.matches(ds); ok {
				v := fieldValue(s.items[i].GetItemId(), dv, ds.Timestamp)
				s.from[i], s.last[i] = key, dv
				vals = append(vals, v)
			}
		}
		if len(vals) > 0 {
			outs = append(outs, out{s.report, vals})
		}
	}
	for _, f := range ds.Fields {
		if f.Value != nil {
			c.last[writerKey(ds)+"/"+f.Name] = f.Value
			c.last[fmt.Sprintf("%s/#%d", writerKey(ds), f.Index)] = f.Value
		}
	}
	c.mu.Unlock()
	for _, o := range outs {
		o.r(o.vals)
	}
}

// silent: a writer sent nothing for the MessageReceiveTimeout while others went on (the reader, which hears them all,
// stays up). The points whose value it sent keep that value as the last known (Part 14's LastUsableValue, Uncertain),
// until it is heard again.
func (c *pubsubConn) silent(key string) {
	c.mu.Lock()
	w := c.seen[key]
	if w == nil || w.quiet {
		c.mu.Unlock()
		return
	}
	if rest := c.silence - time.Since(w.heard); rest > 0 { // heard as the timer fired
		w.timer.Reset(rest)
		c.mu.Unlock()
		return
	}
	w.quiet = true
	type out struct {
		r    func([]*pb.Value)
		vals []*pb.Value
	}
	var outs []out
	for _, s := range c.subs {
		var vals []*pb.Value
		for i := range s.items {
			if s.from[i] == key && s.last[i] != nil {
				vals = append(vals, lastKnown(fieldValue(s.items[i].GetItemId(), s.last[i], time.Time{})))
			}
		}
		if len(vals) > 0 {
			outs = append(outs, out{s.report, vals})
		}
	}
	c.mu.Unlock()
	for _, o := range outs {
		o.r(o.vals)
	}
}

// lastKnown is a value as the last known: a good one's quality says so, a bad one stays bad.
func lastKnown(v *pb.Value) *pb.Value {
	if v.GetQuality() == drv.QualityGood {
		v.Quality = drv.QualityLastKnown
	}
	return v
}

func fieldValue(itemID uint32, dv *ua.DataValue, at time.Time) *pb.Value {
	if dv.SourceTimestamp.IsZero() && !at.IsZero() {
		cp := *dv
		cp.SourceTimestamp = at
		dv = &cp
	}
	return toValue(itemID, dv)
}

func (c *pubsubConn) Identity(ctx context.Context) (string, error) {
	return drv.Identified(ctx, drv.Say("OPC UA PubSub subscriber on {address}", "address", c.cfg.Address)), nil
}

// Read is each field's last value received (bad until its DataSet arrives).
func (c *pubsubConn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		if strings.HasPrefix(it.GetAddress(), "action:") {
			out[i] = c.local.last(localKey(it), it.GetItemId())
			continue
		}
		var dv *ua.DataValue
		var from string
		if ref, err := parseField(it.GetAddress()); err == nil {
			for k, v := range c.last {
				if fieldMatchesKey(ref, k) {
					dv, from = v, k
					break
				}
			}
		}
		if dv == nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		out[i] = toValue(it.GetItemId(), dv)
		if w := c.seen[strings.Join(strings.SplitN(from, "/", 4)[:3], "/")]; w != nil && w.quiet {
			out[i] = lastKnown(out[i])
		}
	}
	return out, nil
}

// fieldMatchesKey: a wildcard address against a received field's key (publisher/group/writer/field).
func fieldMatchesKey(ref *fieldRef, key string) bool {
	parts := strings.SplitN(key, "/", 4)
	if len(parts) != 4 {
		return false
	}
	g, _ := strconv.Atoi(parts[1])
	w, _ := strconv.Atoi(parts[2])
	field := parts[3]
	want := ref.name
	if ref.index >= 0 {
		want = "#" + strconv.Itoa(ref.index)
	}
	return (ref.pub == "*" || ref.pub == parts[0]) && (ref.group < 0 || ref.group == g) && (ref.writer < 0 || ref.writer == w) && field == want
}

// Write calls an action point's Action; a field point is read only (it is what publishers send).
func (c *pubsubConn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		out[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		if !strings.HasPrefix(w.GetItem().GetAddress(), "action:") {
			out[i].Error = "a PubSub field is read only: it is what publishers send"
			continue
		}
		v, err := drv.FromValue(w.GetValue())
		if err == nil {
			err = c.call(ctx, w.GetItem(), v)
		}
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		out[i].Ok = true
	}
	return out, nil
}

// Cyclic: a DataSetMessage's fields are reported as it arrives, each message a report of its own, so the host sends
// them on at once and not gathered for a while (drv.Cyclic).
func (c *pubsubConn) Cyclic() bool { return true }

// Subscribe reports each point's field as its DataSets arrive.
func (c *pubsubConn) Subscribe(_ context.Context, items []*pb.Item, _ uint32, report func([]*pb.Value)) (func(), error) {
	s := &pubsubSub{items: items, report: report, from: make([]string, len(items)), last: make([]*ua.DataValue, len(items))}
	var stops []func()
	for _, it := range items {
		if strings.HasPrefix(it.GetAddress(), "action:") {
			stops = append(stops, c.local.listen(localKey(it), it.GetItemId(), report))
			s.refs = append(s.refs, nil)
			continue
		}
		ref, _ := parseField(it.GetAddress())
		s.refs = append(s.refs, ref)
	}
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	c.subs[id] = s
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.subs, id)
		c.mu.Unlock()
		for _, s := range stops {
			s()
		}
	}, nil
}

// Browse lists the DataSetWriters heard so far, each with its fields.
func (c *pubsubConn) Browse(_ context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	c.mu.Lock()
	keys := make([]string, 0, len(c.seen))
	for k := range c.seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var nodes []*pb.BrowseNode
	for _, k := range keys {
		w := c.seen[k]
		if req.GetFrom() != "" && req.GetFrom() != k {
			continue
		}
		nodes = append(nodes, &pb.BrowseNode{Address: k, Name: fmt.Sprintf("Publisher %s, group %d, writer %d", w.pub, w.group, w.writer), HasChildren: true})
		for _, f := range w.fields {
			n := &pb.BrowseNode{Address: k + "/" + f, Name: f, Parent: k, Readable: true, Count: 1}
			if dv := c.last[k+"/"+f]; dv != nil && dv.Value != nil {
				n.WireType = wireOfDataType[uint32(dv.Value.Type())]
			}
			nodes = append(nodes, n)
		}
	}
	c.mu.Unlock()
	for _, n := range nodes {
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

func (c *pubsubConn) Failed() <-chan error { return c.failed }

func (c *pubsubConn) Close() error {
	c.mu.Lock()
	for _, w := range c.seen {
		if w.timer != nil {
			w.timer.Stop()
		}
	}
	c.mu.Unlock()
	err := c.ps.Close()
	if c.keys != nil {
		_ = c.keys.Close()
	}
	return err
}
