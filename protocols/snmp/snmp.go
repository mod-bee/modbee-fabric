// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package snmp is the gateway's driver for SNMP agents — switches, routers, UPSs, PDUs, printers, servers and the
// networked devices of a plant — on gosnmp (BSD-2). SNMP v1, v2c (a community) and v3 (a user, with
// authentication and privacy). A point is an object instance by its numeric OID (1.3.6.1.2.1.1.3.0 is sysUpTime.0),
// read with GET (many in one request) and written with SET; Browse walks the agent's tree one level at a time,
// naming the well-known MIB-2 objects (there are no MIB files on a gateway). The traps and informs the agent sends are
// taken as they come (trap.go): a point trap:<trap OID> counts them, trap:<trap OID>/<OID> is a variable binding of the
// newest, trap:dropped counts those its credentials refused. Of a switch it also gives each port's link, traffic and
// errors (ports.go) and what it knows of its cables (cabling.go).
package snmp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gosnmp/gosnmp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An OID: two arcs or more (128 at most), as dotted decimals of up to ten digits, a leading dot allowed (as net-snmp
// prints them). Go's regexp refuses the nested counts, so the pattern takes the shape and oid() the limits.
var oidForm = regexp.MustCompile(`^\.?[0-2](\.(0|[1-9][0-9]*))+$`)

// perRequest: OIDs in one GET — agents answer "tooBig" well above this, and a slow one stays responsive.
const perRequest = 30

// browseCap: varbinds one Browse walks at most (a level of a large table stops here, and says so).
const browseCap = 5000

const (
	sysDescr  = "1.3.6.1.2.1.1.1.0"
	sysUpTime = "1.3.6.1.2.1.1.3.0"
	sysName   = "1.3.6.1.2.1.1.5.0"
)

// Config is an SNMP connection's config bag (edge-contract FIELD_PROTOCOLS 'snmp').
type Config struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Version     string `json:"version"`
	Community   string `json:"community"`
	User        string `json:"user"`
	Security    string `json:"securityLevel"`
	AuthProto   string `json:"authProtocol"`
	AuthPass    string `json:"authPassword"`
	PrivProto   string `json:"privProtocol"`
	PrivPass    string `json:"privPassword"`
	ContextName string `json:"contextName"`
	TimeoutMs   int    `json:"timeoutMs"`
	Retries     int    `json:"retries"`
	// TrapPort: the UDP port the agent's notifications come to (162); TrapCommunity: their community, when it is not
	// the community the gateway reads with (v1, v2c).
	TrapPort      int    `json:"trapPort"`
	TrapCommunity string `json:"trapCommunity"`
	// CablingEveryMin: how often all of a switch's cabling is read while no link changes (10).
	CablingEveryMin int `json:"cablingEveryMin"`
}

func (c Config) trapPort() int {
	if c.TrapPort > 0 && c.TrapPort < 65536 {
		return c.TrapPort
	}
	return defaultTrapPort
}

var authProtocols = map[string]gosnmp.SnmpV3AuthProtocol{
	"MD5": gosnmp.MD5, "SHA": gosnmp.SHA, "SHA-224": gosnmp.SHA224, "SHA-256": gosnmp.SHA256, "SHA-384": gosnmp.SHA384, "SHA-512": gosnmp.SHA512,
}
var privProtocols = map[string]gosnmp.SnmpV3PrivProtocol{
	"DES": gosnmp.DES, "AES": gosnmp.AES, "AES-192": gosnmp.AES192, "AES-256": gosnmp.AES256, "AES-192-C": gosnmp.AES192C, "AES-256-C": gosnmp.AES256C,
}

// orDefault is a setting left blank read as its default (the catalog's, which the form shows and does not send).
func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// client is a gosnmp client for the settings, or why they do not make one.
func (c Config) client() (*gosnmp.GoSNMP, error) {
	if strings.TrimSpace(c.Host) == "" {
		return nil, errors.New("the agent's host is not set")
	}
	g := &gosnmp.GoSNMP{
		Target: c.Host, Port: 161, Transport: "udp", Timeout: 3 * time.Second, Retries: 1, MaxOids: perRequest,
		ExponentialTimeout: false,
	}
	if c.Port > 0 {
		g.Port = uint16(c.Port)
	}
	if c.TimeoutMs > 0 {
		g.Timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	if c.Retries > 0 {
		g.Retries = c.Retries
	}
	switch c.Version {
	case "v1", "v2c", "":
		g.Version = gosnmp.Version2c
		if c.Version == "v1" {
			g.Version = gosnmp.Version1
		}
		g.Community = c.Community
		if g.Community == "" {
			return nil, errors.New("SNMP v1 and v2c read with a community (public, on many devices out of the box)")
		}
	case "v3":
		if strings.TrimSpace(c.User) == "" {
			return nil, errors.New("SNMP v3 reads as a user: set the user name")
		}
		usm := &gosnmp.UsmSecurityParameters{UserName: c.User}
		g.Version, g.SecurityModel, g.ContextName = gosnmp.Version3, gosnmp.UserSecurityModel, c.ContextName
		switch c.Security {
		case "noAuthNoPriv":
			g.MsgFlags = gosnmp.NoAuthNoPriv
		case "authNoPriv", "authPriv", "":
			auth, ok := authProtocols[orDefault(c.AuthProto, "SHA-256")]
			if !ok {
				return nil, fmt.Errorf("%q is not an authentication protocol (SHA, SHA-256, SHA-512, MD5 …)", c.AuthProto)
			}
			if len(c.AuthPass) < 8 {
				return nil, errors.New("an SNMP v3 authentication password is at least 8 characters")
			}
			usm.AuthenticationProtocol, usm.AuthenticationPassphrase = auth, c.AuthPass
			g.MsgFlags = gosnmp.AuthNoPriv
			if c.Security != "authNoPriv" {
				priv, ok := privProtocols[orDefault(c.PrivProto, "AES")]
				if !ok {
					return nil, fmt.Errorf("%q is not a privacy protocol (AES, AES-256, DES …)", c.PrivProto)
				}
				if len(c.PrivPass) < 8 {
					return nil, errors.New("an SNMP v3 privacy password is at least 8 characters")
				}
				usm.PrivacyProtocol, usm.PrivacyPassphrase = priv, c.PrivPass
				g.MsgFlags = gosnmp.AuthPriv
			}
		default:
			return nil, fmt.Errorf("%q is not a security level (noAuthNoPriv, authNoPriv, authPriv)", c.Security)
		}
		g.SecurityParameters = usm
	default:
		return nil, fmt.Errorf("%q is not an SNMP version (v1, v2c, v3)", c.Version)
	}
	return g, nil
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "snmp", Label: "SNMP", Operations: []string{"read", "write", "browse", "discover", "test"}}
}

// oid is a point's OID without its leading dot, or why the address is not one.
func oid(address string) (string, error) {
	a := strings.TrimPrefix(strings.TrimSpace(address), ".")
	arcs := strings.Split(a, ".")
	if !oidForm.MatchString(a) || len(arcs) > 128 || slices.ContainsFunc(arcs, func(s string) bool { return len(s) > 10 }) {
		return "", fmt.Errorf("%q is not an OID (1.3.6.1.2.1.1.3.0)", address)
	}
	return a, nil
}

var wireTypes = map[pb.WireType]bool{pb.WireType_INT32: true, pb.WireType_UINT32: true, pb.WireType_UINT64: true, pb.WireType_STRING: true}

func (Protocol) Validate(it *pb.Item) (string, error) {
	if p, normalized, ok, err := trapAddress(it.GetAddress()); ok {
		if err == nil {
			err = p.validate(it.GetWireType())
		}
		if err == nil && drv.Count(it) > 1 {
			err = errors.New("a trap point is one value")
		}
		return normalized, err
	}
	if normalized, ok, err := portPointValid(it); ok {
		if err == nil && drv.Count(it) > 1 {
			err = errors.New("a port's point is one value")
		}
		return normalized, err
	}
	o, err := oid(it.GetAddress())
	if err != nil {
		return "", err
	}
	if !wireTypes[it.GetWireType()] {
		return "", fmt.Errorf("an SNMP object is read as int32 (INTEGER), uint32 (Counter32, Gauge32, TimeTicks), uint64 (Counter64) or text, not %s", strings.ToLower(it.GetWireType().String()))
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an SNMP point is one object: give each column of a table its own tag")
	}
	return o, nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	g, err := c.client()
	if err != nil {
		return nil, err
	}
	g.Context = ctx
	if err := g.Connect(); err != nil {
		return nil, fmt.Errorf("the agent at %s: %w", c.Host, err)
	}
	// UDP proves nothing by opening: the link is up when the agent answers.
	r, err := g.Get([]string{sysUpTime})
	if err != nil {
		_ = g.Conn.Close()
		return nil, explain(err, c)
	}
	if len(r.Variables) == 0 || r.Error != gosnmp.NoError {
		_ = g.Conn.Close()
		if c.Version == "v3" {
			return nil, fmt.Errorf("the agent at %s refused a read of sysUpTime (%s): check the user's rights and security level (a user set up for privacy is refused without it)", c.Host, r.Error)
		}
		return nil, fmt.Errorf("the agent at %s refused a read of sysUpTime (%s): check the community's rights", c.Host, r.Error)
	}
	g.Context = context.Background()
	from, err := addressesOf(ctx, c.Host)
	if err != nil {
		_ = g.Conn.Close()
		return nil, err
	}
	id := drv.ConnectionOf(ctx)
	return &conn{g: g, cfg: c, id: id, from: from, book: bookFor(id), failed: make(chan error, 1)}, nil
}

// addressesOf is the agent's addresses, the sources its notifications are taken from.
func addressesOf(ctx context.Context, host string) (map[netip.Addr]bool, error) {
	out := map[netip.Addr]bool{}
	if a, err := netip.ParseAddr(host); err == nil {
		out[a.Unmap()] = true
		return out, nil
	}
	as, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("the agent's host %s: %w", host, err)
	}
	for _, a := range as {
		out[a.Unmap()] = true
	}
	return out, nil
}

// explain says what an agent's silence or refusal most likely means.
func explain(err error, c Config) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "request timeout"):
		if c.Version == "v3" {
			return fmt.Errorf("no answer from %s: check the address and port, the user, its passwords and protocols (a v3 agent stays silent on a wrong one): %w", c.Host, err)
		}
		return fmt.Errorf("no answer from %s: check the address and port, and the community (an agent stays silent on a wrong one): %w", c.Host, err)
	case strings.Contains(msg, "unknown user") || strings.Contains(msg, "usmStatsUnknownUserNames"):
		return fmt.Errorf("the agent does not know the user %q: %w", c.User, err)
	case strings.Contains(msg, "wrong digest") || strings.Contains(msg, "usmStatsWrongDigests"):
		return fmt.Errorf("the authentication password or protocol is not the agent's: %w", err)
	}
	return err
}

type conn struct {
	mu  sync.Mutex // a gosnmp client runs one request at a time
	g   *gosnmp.GoSNMP
	cfg Config
	id  string // the connection (drv.ConnectionOf), for Trace and its book
	// from: the agent's addresses (its notifications come from one); book: what its notifications set
	from   map[netip.Addr]bool
	book   *book
	failed chan error
	once   sync.Once
	meter  meter
}

func (c *conn) Close() error { return c.g.Conn.Close() }

// lock takes the client for a request of ctx: gosnmp ends a request (and its retries) when its Context does. The
// returned func gives it back.
func (c *conn) lock(ctx context.Context) func() {
	c.mu.Lock()
	c.g.Context = ctx
	return func() {
		c.g.Context = context.Background()
		c.mu.Unlock()
	}
}

func (c *conn) Identity(ctx context.Context) (string, error) {
	defer c.lock(ctx)()
	r, err := c.g.Get([]string{sysName, sysDescr})
	if err != nil {
		return "", err
	}
	name, descr := "", ""
	for _, v := range r.Variables {
		s := text(v)
		switch strings.TrimPrefix(v.Name, ".") {
		case sysName:
			name = s
		case sysDescr:
			descr, _, _ = strings.Cut(s, "\n")
		}
	}
	return strings.Trim(fmt.Sprintf("%s — %s", name, descr), " —"), nil
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	var ports, objects []*pb.Item
	out := map[uint32]*pb.Value{}
	for _, it := range items {
		if a := strings.TrimSpace(it.GetAddress()); a == pointCabling || a == pointTraffic {
			s, err := c.readText(ctx, a)
			if err != nil {
				return nil, err
			}
			out[it.GetItemId()] = drv.ToValue(it.GetItemId(), s, time.Now().UnixMilli())
		} else if _, ok := portAddress(a); ok {
			ports = append(ports, it)
		} else {
			objects = append(objects, it)
		}
	}
	if len(objects) == len(items) {
		return c.readObjects(ctx, items)
	}
	vals, err := c.readPorts(ctx, ports)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, vals)
	if len(objects) > 0 {
		read, err := c.readObjects(ctx, objects)
		if err != nil {
			return nil, err
		}
		for i, v := range read {
			out[objects[i].GetItemId()] = v
		}
	}
	all := make([]*pb.Value, len(items))
	for i, it := range items {
		all[i] = out[it.GetItemId()]
	}
	return all, nil
}

func (c *conn) readObjects(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	defer c.lock(ctx)()
	out := make([]*pb.Value, len(items))
	now := time.Now().UnixMilli()
	for start := 0; start < len(items); start += perRequest {
		batch := items[start:min(start+perRequest, len(items))]
		oids := make([]string, 0, len(batch))
		at := map[string][]int{}
		for i, it := range batch {
			if p, _, ok, err := trapAddress(it.GetAddress()); ok {
				// what the notifications set, as they last set it
				if err == nil && c.book != nil {
					out[start+i] = c.book.value(it, p, now)
				}
				if out[start+i] == nil {
					out[start+i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
				}
				continue
			}
			o, err := oid(it.GetAddress())
			if err != nil {
				out[start+i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
				continue
			}
			if _, seen := at[o]; !seen {
				oids = append(oids, o)
			}
			at[o] = append(at[o], start+i)
		}
		if len(oids) == 0 {
			continue
		}
		r, err := c.g.Get(oids)
		if err != nil {
			return nil, err // the agent stopped answering: the host reconnects
		}
		for _, v := range r.Variables {
			for _, i := range at[strings.TrimPrefix(v.Name, ".")] {
				out[i] = valueFor(items[i], v, now)
			}
		}
		for _, o := range oids {
			for _, i := range at[o] {
				if out[i] == nil {
					out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now)
				}
			}
		}
	}
	return out, nil
}

// valueFor is one object's value as the tag's wire type reads it; an agent's "no such object" is bad quality.
func valueFor(it *pb.Item, v gosnmp.SnmpPDU, now int64) *pb.Value {
	switch v.Type {
	case gosnmp.NoSuchObject, gosnmp.NoSuchInstance, gosnmp.EndOfMibView, gosnmp.Null:
		return drv.Bad(it.GetItemId(), drv.QualityBad, now)
	}
	if it.GetWireType() == pb.WireType_STRING {
		return drv.ToValue(it.GetItemId(), text(v), now)
	}
	n := gosnmp.ToBigInt(v.Value)
	switch v.Type {
	case gosnmp.OctetString:
		// A number an agent gives as text (some do: "23.5"): read it when it is one.
		f, err := strconv.ParseFloat(strings.TrimSpace(text(v)), 64)
		if err != nil {
			return drv.Bad(it.GetItemId(), drv.QualityBad, now)
		}
		return drv.ToValue(it.GetItemId(), f, now)
	case gosnmp.OpaqueFloat, gosnmp.OpaqueDouble:
		return drv.ToValue(it.GetItemId(), toFloat(v.Value), now)
	}
	switch it.GetWireType() {
	case pb.WireType_INT32:
		return drv.ToValue(it.GetItemId(), n.Int64(), now)
	}
	return drv.ToValue(it.GetItemId(), n.Uint64(), now)
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float32:
		return float64(x)
	case float64:
		return x
	}
	return math.NaN()
}

// text is an object's value as people read it: an OCTET STRING as text (or hex when it is not text), an OID or an
// address as written, a number in decimal.
func text(v gosnmp.SnmpPDU) string {
	switch x := v.Value.(type) {
	case []byte:
		if utf8.Valid(x) && !strings.ContainsFunc(string(x), func(r rune) bool { return r < 0x20 && r != '\n' && r != '\r' && r != '\t' }) {
			return strings.TrimRight(string(x), "\x00")
		}
		parts := make([]string, len(x))
		for i, b := range x {
			parts[i] = fmt.Sprintf("%02X", b)
		}
		return strings.Join(parts, ":")
	case string:
		return strings.TrimPrefix(x, ".")
	case nil:
		return ""
	}
	if n := gosnmp.ToBigInt(v.Value); n != nil && v.Type != gosnmp.OpaqueFloat && v.Type != gosnmp.OpaqueDouble {
		return n.String()
	}
	return fmt.Sprint(v.Value)
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	defer c.lock(ctx)()
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		if _, _, ok, _ := trapAddress(it.GetAddress()); ok {
			st.Error = "a trap point is set by the agent's notifications, not written"
			continue
		}
		if _, ok, _ := portPointValid(it); ok {
			st.Error = "a port's point is read, not written"
			continue
		}
		o, err := oid(it.GetAddress())
		if err != nil {
			st.Error = err.Error()
			continue
		}
		v, err := drv.FromValue(w.GetValue())
		if err != nil {
			st.Error = err.Error()
			continue
		}
		pdu, err := setPDU(o, it.GetWireType(), v)
		if err != nil {
			st.Error = err.Error()
			continue
		}
		r, err := c.g.Set([]gosnmp.SnmpPDU{pdu})
		if err != nil {
			return nil, err
		}
		if r.Error != gosnmp.NoError {
			st.Error = fmt.Sprintf("the agent refused the write: %s", r.Error)
			continue
		}
		st.Ok = true
	}
	return out, nil
}

// setPDU is a SET of one object in the SNMP type the wire type stands for, or why the value does not fit it.
func setPDU(o string, w pb.WireType, v any) (gosnmp.SnmpPDU, error) {
	if w == pb.WireType_STRING {
		s, ok := v.(string)
		if !ok {
			s = fmt.Sprint(v)
		}
		return gosnmp.SnmpPDU{Name: o, Type: gosnmp.OctetString, Value: s}, nil
	}
	var f float64
	switch x := v.(type) {
	case int64:
		f = float64(x)
	case uint64:
		f = float64(x)
	case float64:
		f = x
	case bool:
		if x {
			f = 1
		}
	default:
		return gosnmp.SnmpPDU{}, fmt.Errorf("%v is not a number", v)
	}
	if f != math.Trunc(f) {
		return gosnmp.SnmpPDU{}, fmt.Errorf("%v is not a whole number (SNMP numbers are integers)", v)
	}
	switch w {
	case pb.WireType_INT32:
		if f < math.MinInt32 || f > math.MaxInt32 {
			return gosnmp.SnmpPDU{}, fmt.Errorf("%v does not fit an INTEGER", v)
		}
		return gosnmp.SnmpPDU{Name: o, Type: gosnmp.Integer, Value: int(f)}, nil
	case pb.WireType_UINT32:
		if f < 0 || f > math.MaxUint32 {
			return gosnmp.SnmpPDU{}, fmt.Errorf("%v does not fit an Unsigned32", v)
		}
		return gosnmp.SnmpPDU{Name: o, Type: gosnmp.Gauge32, Value: uint(f)}, nil
	}
	return gosnmp.SnmpPDU{}, errors.New("a Counter64 is not written (counters are the agent's)")
}

// Browse lists the objects under an OID, one level: each next arc once — a branch to open, or a value to choose.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.TrimPrefix(strings.TrimSpace(req.GetFrom()), ".")
	if from == branchPorts || strings.HasPrefix(from, branchPorts+"/") {
		return c.browsePorts(ctx, from, max(int(req.GetLimit()), 2000), send)
	}
	if from == "" {
		if err := send(drv.Described(&pb.BrowseNode{Address: branchPorts, Name: "Ports", HasChildren: true}, drv.Say("The network ports of a switch or a device: link, traffic and errors"))); err != nil {
			return err
		}
		for _, root := range []string{"1.3.6.1.2.1", "1.3.6.1.4.1"} {
			if err := send(&pb.BrowseNode{Address: root, Name: nameOf(root), Parent: "", HasChildren: true}); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := oid(from); err != nil {
		return err
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 2000
	}
	type child struct {
		node  *pb.BrowseNode
		order []int
	}
	children := map[string]*child{}
	seen := 0
	unlock := c.lock(ctx)
	walk := func(v gosnmp.SnmpPDU) error {
		seen++
		if seen > browseCap || len(children) >= limit && children[nextArc(from, v.Name)] == nil {
			return errStop
		}
		name := strings.TrimPrefix(v.Name, ".")
		arc := nextArc(from, name)
		if arc == "" {
			return nil
		}
		addr := from + "." + arc
		ch := children[addr]
		if ch == nil {
			n, _ := strconv.Atoi(arc)
			ch = &child{node: &pb.BrowseNode{Address: addr, Name: nameOf(addr), Parent: from}, order: append(arcs(from), n)}
			children[addr] = ch
		}
		if name == addr {
			ch.node.Readable, ch.node.Writable = true, writable(name, v.Type)
			ch.node.WireType = wireOf(v.Type)
			ch.node.Description = fmt.Sprintf("%s = %s", v.Type, preview(v))
		} else {
			ch.node.HasChildren = true
		}
		return nil
	}
	var err error
	if c.g.Version == gosnmp.Version1 {
		err = c.g.Walk(from, walk)
	} else {
		err = c.g.BulkWalk(from, walk)
	}
	unlock()
	if err != nil && !errors.Is(err, errStop) {
		return err
	}
	list := make([]*child, 0, len(children))
	for _, ch := range children {
		list = append(list, ch)
	}
	sort.Slice(list, func(i, j int) bool { return less(list[i].order, list[j].order) })
	for _, ch := range list {
		if err := send(ch.node); err != nil {
			return err
		}
	}
	return nil
}

var errStop = errors.New("enough")

func nextArc(from, name string) string {
	name = strings.TrimPrefix(name, ".")
	if !strings.HasPrefix(name, from+".") {
		return ""
	}
	rest := name[len(from)+1:]
	arc, _, _ := strings.Cut(rest, ".")
	return arc
}

func arcs(o string) []int {
	parts := strings.Split(o, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

func less(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func wireOf(t gosnmp.Asn1BER) pb.WireType {
	switch t {
	case gosnmp.Integer:
		return pb.WireType_INT32
	case gosnmp.Counter32, gosnmp.Gauge32, gosnmp.TimeTicks, gosnmp.Uinteger32:
		return pb.WireType_UINT32
	case gosnmp.Counter64:
		return pb.WireType_UINT64
	}
	return pb.WireType_STRING
}

func preview(v gosnmp.SnmpPDU) string {
	s := text(v)
	if len(s) > 60 {
		s = s[:57] + "…"
	}
	return s
}

// nameOf is a well-known object's MIB name (sysUpTime, ifInOctets.3), else the OID's last arc.
func nameOf(o string) string {
	best := ""
	for prefix := range mib2 {
		if (o == prefix || strings.HasPrefix(o, prefix+".")) && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return o[strings.LastIndex(o, ".")+1:]
	}
	if best == o {
		return mib2[best]
	}
	return mib2[best] + o[len(best):]
}
