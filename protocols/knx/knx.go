// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package knx is the gateway's driver for a KNX installation, on otfabric's go-knx: a tunnel to a KNXnet/IP interface
// (UDP or TCP) or routing (multicast), plain or KNX IP Secure (secure.go). A point is a group address with its
// datapoint type by KNX's name, 1/2/3:DPT_Value_Temp or 1/515:DPT_Switch (values.go), or what is asked of a device or
// of the interface (manage.go).
//
// Values follow the bus, as xknx keeps them: a point's value is the last telegram for its group address; nothing polls.
// A point may be read when the connection comes up, then refreshed never, after N minutes of silence or every N
// minutes, at most `readsPerSecond` reads a second. A point no telegram ever came for reads bad.
package knx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/client"
	"github.com/otfabric/go-knx/knxnetip"
	"github.com/otfabric/go-knx/routing"
	"github.com/otfabric/go-knx/secure"
	"github.com/otfabric/go-knx/tunnel"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The refresh policies (the connection's `refresh`, a point's `options.refresh`).
const (
	refreshNever    = "never"
	refreshIfSilent = "ifSilent"
	refreshEvery    = "every"
	// asConnection: a point's option left to the connection.
	asConnection = "connection"
)

// The transports (the connection's `transport`).
const (
	transportUDP     = "tunnelUdp"
	transportTCP     = "tunnelTcp"
	transportRouting = "routing"
)

// defaultMulticast is KNXnet/IP routing's multicast group and port.
const defaultMulticast = "224.0.23.12:3671"

// priorities: a telegram's priority by its name (the connection's `priority`).
var priorities = map[string]knx.Priority{
	"low": knx.PriorityLow, "normal": knx.PriorityNormal, "urgent": knx.PriorityUrgent, "system": knx.PrioritySystem,
}

// Config is a KNX connection's config bag (edge-contract FIELD_PROTOCOLS 'knx').
type Config struct {
	Transport string `json:"transport"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	// NAT: the interface answers to where each datagram came from (a gateway behind NAT; UDP tunnelling).
	NAT bool `json:"nat"`
	// TunnelAddress is the individual address the tunnel asks for (tunnelling v2), or the keyring's tunnel to use.
	TunnelAddress string `json:"tunnelAddress"`
	// LocalInterface is the network interface (its name or one of its IP addresses) the gateway tunnels or routes from.
	LocalInterface string `json:"localInterface"`
	// MulticastGroup and SourceAddress: routing's group (ip or ip:port) and the individual address it sends from.
	MulticastGroup string `json:"multicastGroup"`
	SourceAddress  string `json:"sourceAddress"`
	// HeartbeatSeconds is how often the interface is asked whether it still knows the tunnel.
	HeartbeatSeconds int    `json:"heartbeatSeconds"`
	Priority         string `json:"priority"`
	// DeviceAccess: a device's properties are managed in a transport connection ("connected", as ETS does) or not.
	DeviceAccess string `json:"deviceAccess"`
	// Security: none, keyring (an ETS .knxkeys and its password) or password (a tunnel user's, or routing's backbone key).
	Security             string  `json:"security"`
	Keyring              string  `json:"keyring"`
	KeyringPassword      string  `json:"keyringPassword"`
	UserID               int     `json:"userId"`
	UserPassword         string  `json:"userPassword"`
	DeviceAuthentication string  `json:"deviceAuthentication"`
	BackboneKey          string  `json:"backboneKey"`
	TimeoutMs            int     `json:"timeoutMs"`
	ReadAtStart          *bool   `json:"readAtStart"`
	Refresh              string  `json:"refresh"`
	RefreshMinutes       int     `json:"refreshMinutes"`
	ReadsPerSecond       float64 `json:"readsPerSecond"`
}

func (c *Config) check() error {
	if c.Transport == "" {
		c.Transport = transportUDP
	}
	switch c.Transport {
	case transportUDP, transportTCP:
		if strings.TrimSpace(c.Host) == "" {
			return errors.New("the KNXnet/IP interface's host is not set")
		}
	case transportRouting:
	default:
		return fmt.Errorf("the transport is tunnelUdp, tunnelTcp or routing (%q)", c.Transport)
	}
	if c.Port == 0 {
		c.Port = 3671
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("the port is 1 to 65535 (%d)", c.Port)
	}
	for name, a := range map[string]string{"tunnel address": c.TunnelAddress, "source address": c.SourceAddress} {
		if a != "" {
			if _, err := knx.ParseIndividualAddress(a); err != nil {
				return fmt.Errorf("the %s is an individual address such as 1.1.250 (%q)", name, a)
			}
		}
	}
	if c.MulticastGroup != "" {
		if _, err := multicastOf(c.MulticastGroup); err != nil {
			return err
		}
	}
	if c.HeartbeatSeconds == 0 {
		c.HeartbeatSeconds = 5
	}
	if c.HeartbeatSeconds < 1 || c.HeartbeatSeconds > 60 {
		return fmt.Errorf("the heartbeat is 1 to 60 seconds (%d)", c.HeartbeatSeconds)
	}
	if c.Priority == "" {
		c.Priority = "low"
	}
	if _, ok := priorities[c.Priority]; !ok {
		return fmt.Errorf("the priority is low, normal, urgent or system (%q)", c.Priority)
	}
	if c.DeviceAccess == "" {
		c.DeviceAccess = "connected"
	}
	if c.DeviceAccess != "connected" && c.DeviceAccess != "connectionless" {
		return fmt.Errorf("device access is connected or connectionless (%q)", c.DeviceAccess)
	}
	if c.Security == "" {
		c.Security = securityNone
	}
	if c.Security != securityNone && c.Security != securityKeyring && c.Security != securityPassword {
		return fmt.Errorf("security is none, keyring or password (%q)", c.Security)
	}
	if c.ReadAtStart == nil {
		yes := true
		c.ReadAtStart = &yes
	}
	if c.Refresh == "" {
		c.Refresh = refreshIfSilent
	}
	if c.Refresh != refreshNever && c.Refresh != refreshIfSilent && c.Refresh != refreshEvery {
		return fmt.Errorf("refresh is never, ifSilent or every (%q)", c.Refresh)
	}
	if c.RefreshMinutes == 0 {
		c.RefreshMinutes = 60
	}
	if c.RefreshMinutes < 1 || c.RefreshMinutes > 1440 {
		return fmt.Errorf("refresh minutes are 1 to 1440 (%d)", c.RefreshMinutes)
	}
	if c.ReadsPerSecond == 0 {
		c.ReadsPerSecond = 10
	}
	if c.ReadsPerSecond < 1 || c.ReadsPerSecond > 50 {
		return fmt.Errorf("reads per second are 1 to 50 (%v)", c.ReadsPerSecond)
	}
	return nil
}

// multicastOf is routing's multicast group as ip:port (the KNXnet/IP port when left out).
func multicastOf(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return defaultMulticast, nil
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		s = net.JoinHostPort(s, "3671")
	}
	ap, err := netip.ParseAddrPort(s)
	if err != nil || !ap.Addr().Is4() || !ap.Addr().IsMulticast() {
		return "", fmt.Errorf("the multicast group is an IPv4 multicast address, or ip:port (%q)", s)
	}
	return ap.String(), nil
}

// interfaceOf is a network interface's name, given as its name or as one of its IP addresses.
func interfaceOf(s string) (name string, ip string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", nil
	}
	addr, perr := netip.ParseAddr(s)
	if perr != nil {
		if _, err := net.InterfaceByName(s); err != nil {
			return "", "", fmt.Errorf("the gateway has no network interface %q", s)
		}
		return s, "", nil
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return "", "", err
	}
	for _, itf := range ifs {
		as, _ := itf.Addrs()
		for _, a := range as {
			if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr() == addr {
				return itf.Name, addr.String(), nil
			}
		}
	}
	return "", "", fmt.Errorf("no network interface of the gateway has the address %s", s)
}

// options is a point's own read-at-start and refresh choices (Item.optionsJson; FIELD_PROTOCOLS 'knx' tagOptions).
type options struct {
	ReadAtStart    string  `json:"readAtStart"`
	Refresh        string  `json:"refresh"`
	RefreshMinutes float64 `json:"refreshMinutes"`
}

// policy is how one point is read: at start or not, and when it is refreshed.
type policy struct {
	readAtStart bool
	refresh     string
	every       time.Duration
}

// policyOf is a point's policy: its own options, each one left out (or "connection") taken from the connection.
func (c *Config) policyOf(it *pb.Item) (policy, error) {
	p := policy{readAtStart: *c.ReadAtStart, refresh: c.Refresh, every: time.Duration(c.RefreshMinutes) * time.Minute}
	if strings.TrimSpace(it.GetOptionsJson()) == "" {
		return p, nil
	}
	var o options
	if err := json.Unmarshal([]byte(it.GetOptionsJson()), &o); err != nil {
		return p, fmt.Errorf("the point's options: %w", err)
	}
	switch o.ReadAtStart {
	case "", asConnection:
	case "yes":
		p.readAtStart = true
	case "no":
		p.readAtStart = false
	default:
		return p, fmt.Errorf("read at start is connection, yes or no (%q)", o.ReadAtStart)
	}
	switch o.Refresh {
	case "", asConnection:
	case refreshNever, refreshIfSilent, refreshEvery:
		p.refresh = o.Refresh
	default:
		return p, fmt.Errorf("refresh is connection, never, ifSilent or every (%q)", o.Refresh)
	}
	if o.RefreshMinutes != 0 {
		if o.RefreshMinutes < 1 || o.RefreshMinutes > 1440 {
			return p, fmt.Errorf("refresh minutes are 1 to 1440 (%v)", o.RefreshMinutes)
		}
		p.every = time.Duration(o.RefreshMinutes * float64(time.Minute))
	}
	return p, nil
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "knx", Label: "KNX (KNXnet/IP)", Operations: []string{"read", "write", "subscribe", "test", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	p, err := pointOf(it)
	if err != nil {
		return "", err
	}
	if _, err := (&Config{ReadAtStart: new(bool), Refresh: refreshNever, RefreshMinutes: 60}).policyOf(it); err != nil {
		return "", err
	}
	return p.tag, nil
}

// heartbeatAttempts: the unanswered heartbeats in a row that end the tunnel (KNXnet/IP's three).
const heartbeatAttempts = 3

// defaultTimeout is how long the interface, or a device asked for a value, has when the connection sets none.
const defaultTimeout = 5 * time.Second

func timeoutOf(ms int) time.Duration {
	if ms <= 0 {
		return defaultTimeout
	}
	return time.Duration(ms) * time.Millisecond
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	b, err := dialLink(ctx, &c)
	if err != nil {
		return nil, err
	}
	cn := newConn(b, c)
	go cn.watch()
	go cn.reader()
	go cn.refresher()
	return cn, nil
}

// dialLink opens the connection's link: its tunnel, or routing.
func dialLink(ctx context.Context, c *Config) (*linkBus, error) {
	sec, err := c.secretsOf()
	if err != nil {
		return nil, err
	}
	timeout := timeoutOf(c.TimeoutMs)
	ifName, ifIP, err := interfaceOf(c.LocalInterface)
	if err != nil {
		return nil, err
	}
	copts := []client.Option{client.WithPriority(priorities[c.Priority])}
	if sec.groups != nil {
		copts = append(copts, client.WithDataSecure(sec.groups))
	}
	b := &linkBus{timeout: timeout, connected: c.DeviceAccess == "connected", tools: sec.tools}
	if c.Transport == transportRouting {
		group, _ := multicastOf(c.MulticastGroup)
		ropts := []routing.Option{routing.WithGroup(group)}
		if ifName != "" {
			ropts = append(ropts, routing.WithInterface(ifName))
		}
		if sec.backbone != nil {
			ropts = append(ropts, routing.WithSecure(*sec.backbone, sec.latency))
		}
		source := routing.DefaultIndividualAddress
		if c.SourceAddress != "" {
			source, _ = knx.ParseIndividualAddress(c.SourceAddress)
			copts = append(copts, client.WithSource(source))
		}
		// Secure routing first takes the synchronisation window of the backbone's timer (about 3.3 s).
		lctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
		defer cancel()
		if b.cl, err = client.ListenRouting(lctx, ropts, copts...); err != nil {
			return nil, fmt.Errorf("routing on %s: %w", group, err)
		}
		on := ""
		if ifName != "" {
			on = " on " + ifName
		}
		kind := "KNXnet/IP routing"
		if sec.backbone != nil {
			kind = "KNX IP Secure routing"
		}
		b.routing = fmt.Sprintf("%s, group %s%s, as %s", kind, group, on, source)
		return b, nil
	}
	b.addr = net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	topts := []tunnel.Option{tunnel.WithConnectTimeout(timeout), tunnel.WithRequestTimeout(timeout),
		tunnel.WithHeartbeat(time.Duration(c.HeartbeatSeconds)*time.Second, timeout, heartbeatAttempts)}
	if c.Transport == transportTCP {
		line := drv.LineDialer(ctx)
		topts = append(topts, tunnel.WithDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			if ifIP != "" {
				d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(ifIP)}
			}
			n, err := d.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return line.Hold(n.(*net.TCPConn)), nil
		}))
	} else if ifIP != "" {
		topts = append(topts, tunnel.WithLocalAddr(ifIP))
	}
	// securely: the options of a secure session as this user (UDP when the transport says so).
	securely := func(opts []tunnel.Option, cr secure.Credentials) []tunnel.Option {
		opts = append(slices.Clone(opts), tunnel.WithSecure(cr))
		if c.Transport == transportUDP {
			opts = append(opts, tunnel.WithUDP())
		}
		return opts
	}
	b.topts = topts
	switch {
	case sec.tunnel != nil:
		b.topts = securely(topts, *sec.tunnel)
		if sec.management != nil {
			b.topts = securely(topts, *sec.management)
		}
		topts = securely(topts, *sec.tunnel)
	case c.Transport == transportTCP:
		topts = append(topts, tunnel.WithTCP())
		b.topts = topts
	case c.NAT:
		topts = append(topts, tunnel.WithNAT(true))
		b.topts = topts
	}
	if c.TunnelAddress != "" && sec.tunnel == nil {
		ia, _ := knx.ParseIndividualAddress(c.TunnelAddress)
		topts = append(topts, tunnel.WithIndividualAddress(ia))
	}
	if b.cl, err = client.DialTunnel(ctx, b.addr, topts, copts...); err != nil {
		if errors.Is(err, knx.ErrTimeout) {
			return nil, fmt.Errorf("no KNXnet/IP interface answered at %s (%s): %w", b.addr, transportName(c.Transport), err)
		}
		return nil, explain(err)
	}
	b.tun, _ = b.cl.Link().(*tunnel.Conn)
	return b, nil
}

func transportName(t string) string {
	if t == transportTCP {
		return "TCP"
	}
	return "UDP"
}

// explain turns a gateway's refusals into what to do about them.
func explain(err error) error {
	if errors.Is(err, knx.ErrSecurity) {
		return fmt.Errorf("the KNX IP Secure session was refused (the tunnel user and its password, the device authentication code, or the keyring and its password): %w", err)
	}
	var st *knxnetip.StatusError
	if !errors.As(err, &st) {
		return err
	}
	switch st.Status {
	case knxnetip.StatusNoMoreConnections:
		return fmt.Errorf("the KNXnet/IP gateway has no free tunnel (each client takes one; free one, or add tunnels in ETS): %w", err)
	case knxnetip.StatusConnectionType, knxnetip.StatusTunnellingLayer:
		return fmt.Errorf("the KNXnet/IP device does not offer this tunnelling (a router that only routes, tunnelling off in ETS, a secured interface asked for a plain tunnel, or a tunnel address it does not give): %w", err)
	}
	return err
}

type conn struct {
	pc  bus
	cfg Config

	mu        sync.Mutex
	state     map[knx.GroupAddress]*groupState
	listeners map[int]func(ga knx.GroupAddress)
	next      int

	queue  chan busRead // reads for the bus (start-up and refresh), one queued per group address at a time
	slotMu sync.Mutex
	nextAt time.Time // when the next read may go out (readsPerSecond)
	gap    time.Duration
	failed chan error
	done   chan struct{}
	ctx    context.Context // the connection's life: cancelled when it closes
	cancel context.CancelFunc
	once   sync.Once
}

func newConn(pc bus, cfg Config) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{ctx: ctx, cancel: cancel, pc: pc, cfg: cfg, state: map[knx.GroupAddress]*groupState{},
		listeners: map[int]func(knx.GroupAddress){}, queue: make(chan busRead, 4096),
		gap: time.Duration(float64(time.Second) / cfg.ReadsPerSecond), failed: make(chan error, 1), done: make(chan struct{})}
	pc.OnTelegram(c.onValue) // stamped with the time the library received the telegram
	return c
}

func (c *conn) Close() error {
	c.once.Do(func() { close(c.done); c.cancel() })
	return c.pc.Close()
}

// Failed: the gateway stopped confirming the tunnel (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) gone() error {
	select {
	case <-c.pc.Done():
		msg := fmt.Sprintf("the KNXnet/IP gateway at %s:%d no longer confirms the tunnel (gone, or restarted)", c.cfg.Host, c.cfg.Port)
		if c.cfg.Transport == transportRouting {
			msg = "routing ended"
		}
		if err := c.pc.Err(); err != nil {
			return fmt.Errorf("%s: %w", msg, err)
		}
		return errors.New(msg)
	default:
		return nil
	}
}

func (c *conn) fail(err error) {
	select {
	case c.failed <- err:
	default:
	}
}

func (c *conn) watch() {
	select {
	case <-c.done:
	case <-c.pc.Done():
		c.fail(c.gone())
	}
}

// Identity: the KNXnet/IP interface as it describes itself and the tunnel's own address, or what routing listens on.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if err := c.gone(); err != nil {
		return "", err
	}
	d, err := c.pc.Describe(ctx)
	if err != nil {
		return drv.Identified(ctx, drv.Say("KNXnet/IP gateway at {host}:{port}", "host", c.cfg.Host, "port", c.cfg.Port)), nil
	}
	return d, nil
}

// nameOf is an interface's friendly name, or what it is when it has none.
func nameOf(d knxnetip.DeviceInfo) string {
	if name := strings.TrimSpace(strings.TrimRight(d.Name, "\x00")); name != "" {
		return name
	}
	return "KNXnet/IP gateway"
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		p, err := pointOf(it)
		if err != nil {
			st.Error = err.Error()
			continue
		}
		if p.m != nil {
			if err := c.writeManaged(ctx, w, p); err != nil {
				if gone := c.gone(); gone != nil {
					return nil, gone
				}
				st.Error = err.Error()
				continue
			}
			st.Ok = true
			continue
		}
		v, err := drv.FromValue(w.GetValue())
		var gv apdu.GroupValue
		if err == nil {
			gv, err = encode(p, v)
		}
		if err != nil {
			st.Error = err.Error()
			continue
		}
		c.follow(p.ga)
		if err := c.pc.Write(ctx, p.ga, gv); err != nil {
			if gone := c.gone(); gone != nil {
				return nil, gone
			}
			st.Error = err.Error()
			continue
		}
		// The write, on the bus, is the group's value (the tunnel does not hand the gateway its own telegrams back).
		c.onValue(p.ga, gv.Data, time.Now())
		st.Ok = true
	}
	return out, nil
}
