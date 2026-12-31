// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package logix is the gateway's EtherNet/IP driver, on otfabric's go-ethernetip: Logix (ControlLogix, CompactLogix,
// Micro800) tags by name — members and elements anywhere, a bit at the end, a structure whole as JSON — the attributes
// of any CIP device's objects (@class/instance/attribute), and a Class 1 or Class 0 I/O connection to an adapter's
// assemblies (I:<offset>, O:<offset>, I:run, O:run). A Logix controller is reached along a route path (1,0; hops
// through modules 1,4,2,192.168.1.20,1,0; network nodes 2,5); requests go over a Class 3 connection or unconnected.
package logix

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	ethernetip "github.com/otfabric/go-ethernetip"
	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/client"
	ablogix "github.com/otfabric/go-ethernetip/logix"
	"github.com/otfabric/go-ethernetip/scanner"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Config is an EtherNet/IP connection's config bag (edge-contract FIELD_PROTOCOLS 'ethernet-ip').
type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Controller is "logix" (ControlLogix, CompactLogix: reached along Path), "micro800" (on its own port, no route) or
	// "device" (any other CIP device: its attributes and I/O, along Path when one is given).
	Controller string `json:"controller"`
	Path       string `json:"path"`
	TimeoutMs  int    `json:"timeoutMs"`
	// Messaging is "connected" (a Class 3 connection, the default) or "unconnected" (each request on its own).
	Messaging string `json:"messaging"`
	// ConnectionSize is "standard" (up to 511 octets a message) or "large" (Large_Forward_Open, 4002 octets).
	ConnectionSize string `json:"connectionSize"`
	// TLS: EtherNet/IP over TLS (CIP Security's transport, port 2221), with the CA that signed the device's certificate
	// (empty: the system's), the name it carries, and the gateway's own certificate for a device that asks for one.
	TLS        bool   `json:"tls"`
	CaPem      string `json:"caPem"`
	ServerName string `json:"serverName"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`
	IOConfig
	// EDS is the device's Electronic Data Sheet, as text: its parameters become points, and the I/O connection is
	// checked against it and completed from it.
	EDS string `json:"eds"`
}

// route is the route path: Path for a Logix controller (1,0 when not set) and, when given, for another device; none
// ("") for a Micro800.
func (c Config) route() (string, error) {
	p := strings.ReplaceAll(strings.TrimSpace(c.Path), " ", "")
	switch c.Controller {
	case "micro800":
		return "", nil
	case "device":
		if p == "" {
			return "", nil
		}
	case "", "logix":
		if p == "" {
			return "1,0", nil
		}
	default:
		return "", fmt.Errorf("%q is not a controller (logix, micro800 or device)", c.Controller)
	}
	if !routePath.MatchString(p) {
		return "", fmt.Errorf("route path %q: pairs of a port and a slot, node or IP address, e.g. 1,0 or 1,4,2,192.168.1.20,1,0", c.Path)
	}
	return p, nil
}

// routePath: pairs of a port (1–14) and its link — a slot or node number, or an IPv4 address.
var routePath = regexp.MustCompile(`^(1[0-4]|[1-9]),(\d{1,3}|\d{1,3}(\.\d{1,3}){3})(,(1[0-4]|[1-9]),(\d{1,3}|\d{1,3}(\.\d{1,3}){3}))*$`)

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "ethernet-ip", Label: "EtherNet/IP", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	if _, err := parse(it); err != nil {
		return "", err
	}
	return strings.TrimSpace(it.GetAddress()), nil
}

// tlsConfig is the TLS the connection asks for.
func (c Config) tlsConfig() (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(c.ServerName)}
	if t.ServerName == "" {
		t.ServerName = strings.TrimSpace(c.Host)
	}
	if pem := strings.TrimSpace(c.CaPem); pem != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(pem)) {
			return nil, errors.New("the device's CA is not a PEM certificate")
		}
		t.RootCAs = pool
	}
	if strings.TrimSpace(c.CertPem) != "" {
		cert, err := tls.X509KeyPair([]byte(c.CertPem), []byte(c.KeyPem))
		if err != nil {
			return nil, fmt.Errorf("the gateway's certificate and key: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	return t, nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if strings.TrimSpace(c.Host) == "" {
		return nil, errors.New("the device's host is not set")
	}
	if c.Port == 0 {
		c.Port = 44818
	}
	route, err := c.route()
	if err != nil {
		return nil, err
	}
	path, err := portSegments(route)
	if err != nil {
		return nil, err
	}
	var info *edsInfo
	if strings.TrimSpace(c.EDS) != "" {
		var given map[string]json.RawMessage
		_ = json.Unmarshal([]byte(configJSON), &given)
		if info, err = loadEDS(c.EDS); err != nil {
			return nil, err
		}
		if err := info.fill(&c.IOConfig, given); err != nil {
			return nil, err
		}
	}
	io, err := c.IOConfig.scanner()
	if err != nil {
		return nil, err
	}
	timeout := defaultTimeout
	if c.TimeoutMs > 0 {
		timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	opts := []client.Option{client.WithTimeout(timeout)}
	if c.TLS {
		t, err := c.tlsConfig()
		if err != nil {
			return nil, err
		}
		opts = append(opts, client.WithTLS(t))
	}
	if path != nil && c.Messaging == "unconnected" {
		// Unconnected requests go along the route (Unconnected_Send); a connection names it in its own path.
		opts = append(opts, client.WithRoute(path))
	}
	if io != nil {
		// The I/O connection outlives a lost session: it registers a new one to reopen.
		opts = append(opts, client.WithAutoReconnect())
	}
	opts = append(opts, client.WithDialer(drv.LineDialer(ctx)))
	cl, err := client.Dial(ctx, fmt.Sprintf("%s:%d", strings.TrimSpace(c.Host), c.Port), opts...)
	if err != nil {
		return nil, err
	}
	cn := &conn{cl: cl, doer: cl, cfg: c, path: route, ioCfg: io, eds: info, ioOpened: make(chan struct{}), closed: make(chan struct{}),
		boolArrays: map[string]bool{}, intSizes: map[string]int{}, lists: map[string][]ablogix.Tag{}}
	maxData := 0
	switch c.Messaging {
	case "unconnected":
	case "", "connected":
		// Tags are read and written over a connection (Class 3) to the device's Message Router, along the route: a
		// Micro800 takes tag services only that way, and a Logix answers them faster.
		o := client.ConnectionOptions{Timeout: timeout, Path: append(path, cip.MessageRouterPath()...)}
		if c.ConnectionSize == "large" {
			o.Large, o.Size, maxData = true, largeConnection, largeConnection-headroom
		}
		if cn.cn, err = cl.OpenConnection(ctx, o); err != nil {
			_ = cl.Close()
			return nil, err
		}
		cn.doer = cn.cn
	default:
		_ = cl.Close()
		return nil, fmt.Errorf("%q is not a way of messaging (connected or unconnected)", c.Messaging)
	}
	var lo []ablogix.ClientOption
	if maxData > 0 {
		lo = append(lo, ablogix.WithMaxData(maxData))
	}
	cn.tags = ablogix.NewClient(cn.doer, lo...)
	if io != nil {
		return &ioConn{conn: cn}, nil
	}
	return cn, nil
}

const (
	// defaultTimeout: how long the device has to answer when the connection sets none.
	defaultTimeout = 5 * time.Second
	// largeConnection is a large connection's size, as Logix programming tools open it; headroom what a reply's
	// framing takes of it.
	largeConnection = 4002
	headroom        = 102
)

// portSegments is a route path (1,4,2,192.168.1.20,1,0: pairs of a port and its link) as CIP port segments.
func portSegments(route string) (cip.Path, error) {
	if route == "" {
		return nil, nil
	}
	words := strings.Split(route, ",")
	pairs := make([]string, 0, len(words)/2)
	for i := 0; i+1 < len(words); i += 2 {
		pairs = append(pairs, words[i]+"/"+words[i+1])
	}
	return cip.ParseRoute(strings.Join(pairs, ","))
}

type conn struct {
	cl   *client.Client
	cn   *client.Conn // nil when unconnected
	doer client.Doer  // the connection, or the session itself
	tags *ablogix.Client
	cfg  Config
	path string
	// The I/O connection the settings ask for (nil for none), opened with the first I/O point read or written: a
	// connection that only browses or tests takes no ownership of the device's outputs.
	ioCfg    *scanner.IOConfig
	ioMu     sync.Mutex
	io       *ioLink
	ioErr    error
	eds      *edsInfo // nil without an EDS
	ioOpened chan struct{}
	closed   chan struct{}

	mu sync.Mutex
	// What the controller has told of its tags: which paths are BOOL arrays (kept as DWORDs), the size of the integer
	// a bit belongs to, and the tag lists by scope ("" for the controller's, "Program:Main" for a program's).
	boolArrays map[string]bool
	intSizes   map[string]int
	noRMW      bool     // the controller has no Read_Modify_Write_Tag: a bit is written with its whole integer
	bits       drv.Turn // one integer read, changed and written back at a time
	lists      map[string][]ablogix.Tag
	lastReset  int64
}

// WritesAlone: a bit addressed as one is written alone, or refused (drv.AloneWriter).
func (c *conn) WritesAlone() {}

func (c *conn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	close(c.closed)
	c.ioMu.Lock()
	if c.io != nil {
		c.io.close(ctx)
	}
	c.ioMu.Unlock()
	if c.cn != nil {
		_ = c.cn.Close(ctx)
	}
	return c.cl.Close()
}

// refused: the device answered, refusing (a CIP general status: no such tag, a type that does not match) — the point
// is bad, the link is up.
func refused(err error) bool {
	var ce *ethernetip.CIPError
	return errors.As(err, &ce)
}

// identity is the CIP Identity object of what the requests reach.
func (c *conn) identity(ctx context.Context) (cip.Identity, error) {
	if c.cn != nil {
		return c.cn.Identity(ctx)
	}
	return c.cl.Identity(ctx)
}

// Identity: the module the requests reach (its product name from the CIP Identity object), a Logix controller's
// project, and the route on.
func (c *conn) Identity(ctx context.Context) (string, error) {
	var product, project string
	id, err := c.identity(ctx)
	switch {
	case err == nil:
		product = strings.TrimSpace(id.ProductName)
	case !refused(err):
		return "", err
	}
	if c.cfg.Controller != "device" {
		if name, err := c.tags.ProgramName(ctx); err == nil {
			project = strings.TrimSpace(name)
		}
	}
	host, port := c.cfg.Host, c.cfg.Port
	var at drv.Words
	switch {
	case product != "" && project != "":
		at = drv.Say("{who} (project {project}) at {host}:{port}", "who", product, "project", project, "host", host, "port", port)
	case product != "":
		at = drv.Say("{who} at {host}:{port}", "who", product, "host", host, "port", port)
	case c.cfg.Controller == "device":
		at = drv.Say("CIP device at {host}:{port}", "host", host, "port", port)
	case c.cfg.Controller == "micro800" && project != "":
		at = drv.Say("Micro800 controller (project {project}) at {host}:{port}", "project", project, "host", host, "port", port)
	case c.cfg.Controller == "micro800":
		at = drv.Say("Micro800 controller at {host}:{port}", "host", host, "port", port)
	case project != "":
		at = drv.Say("Logix controller (project {project}) at {host}:{port}", "project", project, "host", host, "port", port)
	default:
		at = drv.Say("Logix controller at {host}:{port}", "host", host, "port", port)
	}
	parts := []drv.Words{at}
	if c.path != "" {
		parts = append(parts, drv.Say("route path {path}", "path", c.path))
	}
	if c.ioCfg != nil {
		parts = append(parts, c.describeIO()...)
	}
	return drv.Identified(ctx, parts...), nil
}

// Read reads the points once, through a plan made for them.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan: a scan's points parsed once and sorted by kind.
type readPlan struct {
	c                          *conn
	items                      []*pb.Item
	ps                         []point
	bad, tags, attrs, ios, fns []int
}

func (c *conn) Plan(items []*pb.Item) drv.ReadPlan {
	r := &readPlan{c: c, items: items, ps: make([]point, len(items))}
	for i, it := range items {
		p, err := parse(it)
		switch {
		case err != nil:
			r.bad = append(r.bad, i)
			continue
		case p.kind == kindTag:
			r.tags = append(r.tags, i)
		case p.kind == kindAttr:
			r.attrs = append(r.attrs, i)
		case p.kind == kindParam, p.kind == kindReset, p.kind == kindProgram:
			r.fns = append(r.fns, i)
		default:
			r.ios = append(r.ios, i)
		}
		r.ps[i] = p
	}
	return r
}

// Read reads each kind of point its own way: tags many to a request, attributes one by one, the I/O images from
// what the connection last carried.
func (r *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	c, items, ps := r.c, r.items, r.ps
	out := make([]*pb.Value, len(items))
	for _, i := range r.bad {
		out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
	}
	// The I/O points first: opening the I/O connection sends the device its configuration data, so an attribute of
	// the configuration assembly read in the same request reads what the connection set, not what was there before.
	for _, i := range r.ios {
		out[i] = c.ioValue(ctx, items[i], ps[i])
	}
	if err := c.readTags(ctx, items, ps, r.tags, out); err != nil {
		return nil, err
	}
	for _, i := range r.attrs {
		v, err := c.readAttr(ctx, items[i], ps[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	for _, i := range r.fns {
		read := c.readParam
		switch ps[i].kind {
		case kindReset:
			read = c.readReset
		case kindProgram:
			read = c.readProgram
		}
		v, err := read(ctx, items[i], ps[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		p, err := parse(it)
		var v any
		if err == nil {
			v, err = drv.FromValue(w.GetValue())
		}
		if err != nil {
			st.Error = err.Error()
			continue
		}
		switch p.kind {
		case kindTag:
			err = c.writeTag(ctx, it, p, v, w.GetAlone())
		case kindAttr:
			err = c.writeAttr(ctx, p, v, w.GetAlone())
		case kindParam:
			err = c.writeParam(ctx, p, v)
		case kindReset:
			err = c.writeReset(ctx, v)
		case kindProgram:
			err = refuse("%s is only read", it.GetAddress())
		default:
			err = c.writeIO(ctx, p, v)
		}
		if out[i], err = statusOf(it, err); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// statusOf is what became of a write: its status, or the error that ended the connection.
func statusOf(it *pb.Item, err error) (*pb.WriteStatus, error) {
	st := &pb.WriteStatus{ItemId: it.GetItemId()}
	var why problem
	switch {
	case err == nil:
		st.Ok = true
	case refused(err), errors.As(err, &why):
		st.Error, st.Cause = err.Error(), drv.CauseOf(err)
	default:
		return nil, err
	}
	return st, nil
}

// problem is a written value that does not fit its point: the write is refused, the link is up.
type problem struct{ error }

func (p problem) Unwrap() error { return p.error }

func refuse(format string, a ...any) error { return problem{fmt.Errorf(format, a...)} }
