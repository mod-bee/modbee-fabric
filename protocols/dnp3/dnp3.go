// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package dnp3 is the gateway's DNP3 (IEEE 1815) master, on otfabric's go-dnp3: over TCP (with TLS, and as a dual
// end point), UDP, a serial port, or waiting for an outstation that connects to the gateway; with Secure
// Authentication v5 when the connection has an update key.
//
// A connection is one outstation: an integrity poll on connect (which also proves the link addresses), then event
// polls, unsolicited reports and a periodic integrity poll. Points are served from the last report of each, with
// their DNP3 flags as quality and an event's own time. Addresses: address.go; writes and operations: write.go.
package dnp3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// firstReport: how long a read waits for a point the outstation has not reported yet.
const firstReport = 3 * time.Second

// Config is a DNP3 connection's config bag (edge-contract FIELD_PROTOCOLS 'dnp3').
type Config struct {
	// Transport: "tcp" (the default), "udp", "serial", or "listen" (the outstation connects to the gateway).
	Transport string `json:"transport"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	// ListenPort: with tcp, also take the outstation's own connections there (a dual end point); with listen, the
	// port the gateway listens on.
	ListenPort int `json:"listenPort"`
	// TLS (IEC 62351-3) on tcp and listen: the CA both ends trust, the gateway's certificate and key.
	TLS        bool   `json:"tls"`
	CaPem      string `json:"caPem"`
	CertPem    string `json:"certPem"`
	KeyPem     string `json:"keyPem"`
	ServerName string `json:"serverName"`
	// A serial line.
	SerialPort string `json:"serialPort"`
	BaudRate   int    `json:"baudRate"`
	DataBits   int    `json:"dataBits"`
	Parity     string `json:"parity"`
	StopBits   int    `json:"stopBits"`
	// Flow control and RS-485 mode of the serial line.
	serialtext.Lines
	// OutstationAddress is the device's link address; MasterAddress the gateway's, as the device expects it.
	OutstationAddress *int `json:"outstationAddress"`
	MasterAddress     *int `json:"masterAddress"`
	IntegrityS        int  `json:"integrityS"`
	// EventScanMs: the class 1–3 poll's period; 0 relies on unsolicited reports alone.
	EventScanMs *int `json:"eventScanMs"`
	// MaxEventsPerPoll: an event poll asks for at most this many events of each class (0: all of them).
	MaxEventsPerPoll int   `json:"maxEventsPerPoll"`
	Unsolicited      *bool `json:"unsolicited"`
	// AutoEventPoll: poll a class as soon as the outstation reports events in it.
	AutoEventPoll bool `json:"autoEventPoll"`
	// Control: "select-operate" (the default), "direct", or "direct-no-ack".
	Control string `json:"control"`
	// TimeSync: what answers the outstation's request for the time: "auto" (the default), "lan", "non-lan",
	// "clear" (clear the request only) or "none".
	TimeSync string `json:"timeSync"`
	// The link layer: confirmed frames (serial only), its retries, the keep-alive.
	LinkConfirmed bool `json:"linkConfirmed"`
	LinkRetries   int  `json:"linkRetries"`
	KeepAliveS    int  `json:"keepAliveS"`
	// RequestAttempts: tries of a request that is safe to repeat (reads, time, class assignment, file reads).
	RequestAttempts    int `json:"requestAttempts"`
	MaxFragment        int `json:"maxFragment"`
	MaxRequestFragment int `json:"maxRequestFragment"`
	// Secure Authentication v5: on with an update key (hex, 16 or 32 octets).
	SaUpdateKey      string `json:"saUpdateKey"`
	SaUser           int    `json:"saUser"`
	SaMac            string `json:"saMac"`
	SaKeyChangeS     *int   `json:"saKeyChangeS"`
	SaKeyChangeCount int    `json:"saKeyChangeCount"`
	SaAggressive     bool   `json:"saAggressive"`
	// The login the outstation's file system asks for (AUTHENTICATE_FILE); none when empty.
	FileUser      string `json:"fileUser"`
	FilePassword  string `json:"filePassword"`
	FileBlockSize int    `json:"fileBlockSize"`
	TimeoutMs     int    `json:"timeoutMs"`
}

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "dnp3", Label: "DNP3", Operations: []string{"read", "write", "subscribe", "browse", "test"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	ok := false
	for _, w := range a.wires() {
		ok = ok || w == it.GetWireType()
	}
	if !ok {
		return "", fmt.Errorf("%s is not read or written as %s", a.normal(), strings.ToLower(it.GetWireType().String()))
	}
	if drv.Count(it) > 1 {
		return "", errors.New("one DNP3 point at a time (an index, not a range)")
	}
	if _, err := controlOf(it); err != nil {
		return "", err
	}
	return a.normal(), nil
}

// report is a point's last value as the outstation sent it, or an operation's last outcome.
type report struct {
	value   any // bool, uint8, uint32, uint64, int64, float64, string, []byte, time.Time or a JSON object
	quality uint32
	at      int64
}

type conn struct {
	cfg      Config
	m        *client.Client
	cancel   context.CancelFunc
	unlisten func()
	where    string
	key      string
	users    int // under liveMu
	files    sync.Mutex
	silent   atomic.Int32

	mu        sync.Mutex
	last      map[string]report
	attrAt    map[string]time.Time
	listeners map[int]func(string, report)
	next      int

	failed chan error
	once   sync.Once
	// line is the serial port a serial line is on (nil: not a serial line).
	line *openedLine
}

// An outstation keeps one association per master address: a second dial of the same settings while a connection
// is up (Browse, Test) shares it instead of opening another, which the outstation would refuse or which would take
// the serial line from the first.
var (
	liveMu sync.Mutex
	live   = map[string]*conn{}
)

// borrowed is a share of a live connection; its Close leaves the connection to its owner.
type borrowed struct{ *conn }

func (b borrowed) Close() error { b.release(); return nil }

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	liveMu.Lock()
	if c := live[configJSON]; c != nil && c.up() {
		c.users++
		liveMu.Unlock()
		return borrowed{c}, nil
	}
	liveMu.Unlock()
	cn, err := connect(ctx, configJSON)
	if err != nil {
		return nil, err
	}
	liveMu.Lock()
	cn.key, cn.users = configJSON, 1
	live[configJSON] = cn
	liveMu.Unlock()
	return cn, nil
}

// up: connected, and not failed.
func (c *conn) up() bool {
	select {
	case err := <-c.failed:
		c.failed <- err
		return false
	default:
	}
	return c.m.State() == dnp3.StateConnected
}

// release ends one user's share; the last closes the connection.
func (c *conn) release() {
	liveMu.Lock()
	c.users--
	last := c.users <= 0
	if last && live[c.key] == c {
		delete(live, c.key)
	}
	liveMu.Unlock()
	if last {
		c.shut()
	}
}

func connect(ctx context.Context, configJSON string) (*conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	cn := &conn{cfg: c, last: map[string]report{}, attrAt: map[string]time.Time{}, listeners: map[int]func(string, report){},
		failed: make(chan error, 1)}
	opts, err := cn.options()
	if err != nil {
		return nil, err
	}
	tr, err := transportOf(ctx, &c)
	if err != nil {
		return nil, err
	}
	cn.where, cn.unlisten, cn.line = tr.where, tr.release, tr.line
	m, err := client.Dial(ctx, tr.addr, append(opts, tr.opts...)...)
	if err != nil {
		cn.unlisten()
		return nil, tr.failure(err, cn.timeout())
	}
	cn.m = m
	pctx, pcancel := context.WithTimeout(ctx, cn.timeout())
	defer pcancel()
	res, err := m.IntegrityPoll(pctx)
	if err != nil {
		cn.shut()
		if errors.Is(err, dnp3.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("the outstation at %s did not answer an integrity poll: %s", cn.where, tr.silence)
		}
		return nil, fmt.Errorf("the integrity poll: %w", err)
	}
	cn.settle(res) // what Browse lists, at once
	run, cancel := context.WithCancel(context.Background())
	cn.cancel = cancel
	integrity := time.Duration(max(c.IntegrityS, 10)) * time.Second
	if c.IntegrityS == 0 {
		integrity = 300 * time.Second
	}
	go cn.every(run, integrity, func(ctx context.Context) (*client.Result, error) { return m.IntegrityPoll(ctx) })
	if ms := intOr(c.EventScanMs, 1000); ms > 0 {
		go cn.every(run, time.Duration(ms)*time.Millisecond, cn.eventPoll)
	}
	return cn, nil
}

// eventPoll reads classes 1–3: every event, or at most the configured number of each class.
func (c *conn) eventPoll(ctx context.Context) (*client.Result, error) {
	if n := c.cfg.MaxEventsPerPoll; n > 0 {
		return c.m.Read(ctx, app.CountOf(app.G60V2, uint32(n)), app.CountOf(app.G60V3, uint32(n)), app.CountOf(app.G60V4, uint32(n)))
	}
	return c.m.EventPoll(ctx, 1, 2, 3)
}

// every runs a poll at its period until ctx ends (an outstation that does not answer one is the state handler's to
// report).
func (c *conn) every(ctx context.Context, period time.Duration, poll func(context.Context) (*client.Result, error)) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, period+c.timeout())
			_, err := poll(pctx) // the handler keeps what it carries
			cancel()
			c.answered(err)
		}
	}
}

// answered counts the polls nothing answered in a row: over UDP or a serial line nothing else tells a silent
// outstation from a busy one, so two in a row are a failed connection (drv.Watcher), which the host redials.
func (c *conn) answered(err error) {
	if c.line != nil {
		err = c.line.note(err)
	}
	if err == nil || !lost(err) {
		c.silent.Store(0)
		return
	}
	if c.silent.Add(1) >= 2 {
		c.once.Do(func() { c.failed <- fmt.Errorf("the outstation at %s stopped answering: %w", c.where, err) })
	}
}

func (c *conn) timeout() time.Duration {
	if c.cfg.TimeoutMs > 0 {
		return time.Duration(c.cfg.TimeoutMs) * time.Millisecond
	}
	return 5 * time.Second
}

// onState: the outstation's connection lost is a failed connection (drv.Watcher): the host shows it and redials.
func (c *conn) onState(st dnp3.State, err error) {
	if st != dnp3.StateDisconnected {
		return
	}
	if err == nil {
		err = errors.New("the outstation's connection closed")
	}
	c.once.Do(func() { c.failed <- err })
}

func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) Close() error {
	c.release()
	return nil
}

// shut closes the connection: its polls, the master, the port it listens on.
func (c *conn) shut() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.m != nil {
		_ = c.m.Close()
	}
	if c.unlisten != nil {
		c.unlisten()
	}
}

func (c *conn) Identity(ctx context.Context) (string, error) {
	if c.m.State() != dnp3.StateConnected {
		return "", errors.New("the outstation is not connected")
	}
	outstation := intOr(c.cfg.OutstationAddress, 10)
	// The device's own name, when it reports its attributes (one request; a device without them answers no object).
	actx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	if attrs, err := c.m.ReadAttributes(actx, 254); err == nil {
		name := ""
		for _, v := range []uint8{252, 250, 247} {
			if a, ok := attrs[v]; ok && a.Type == app.AttrVisibleString && a.Text() != "" {
				name = strings.TrimSpace(name + " " + a.Text())
			}
		}
		if name != "" {
			return drv.Identified(ctx, drv.Say("DNP3 outstation {outstation} at {where}: {name}", "outstation", outstation, "where", c.where, "name", name)), nil
		}
	}
	return drv.Identified(ctx, drv.Say("DNP3 outstation {outstation} at {where}", "outstation", outstation, "where", c.where)), nil
}
