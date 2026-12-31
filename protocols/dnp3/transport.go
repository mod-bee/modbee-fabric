// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/serialtext"
	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/link"
	"github.com/otfabric/go-dnp3/secauth"
	"github.com/otfabric/go-serial"
)

// options: the master's settings every transport shares.
func (c *conn) options(ctx context.Context) ([]client.Option, error) {
	cfg := c.cfg
	outstation, own := intOr(cfg.OutstationAddress, 10), intOr(cfg.MasterAddress, 1)
	if outstation < 0 || outstation > 65519 || own < 0 || own > 65519 || outstation == own {
		return nil, errors.New("the outstation's and the master's link addresses are two different numbers, 0 to 65519")
	}
	// IEEE 1815-2012 5.1.1.2 Rule 1: an integrity poll at master startup, also without unsolicited reporting
	startup := client.Startup{DisableUnsolicited: true, Integrity: true}
	if cfg.Unsolicited == nil || *cfg.Unsolicited {
		startup.EnableUnsolicited = []int{1, 2, 3}
	}
	lk := client.Link{Confirmed: cfg.LinkConfirmed && cfg.Transport == "serial", Retries: max(cfg.LinkRetries, 0), KeepAlive: 30 * time.Second}
	if cfg.KeepAliveS > 0 {
		lk.KeepAlive = time.Duration(cfg.KeepAliveS) * time.Second
	}
	opts := []client.Option{
		client.WithDialer(drv.LineDialer(ctx)),
		client.WithAddresses(link.Address(own), link.Address(outstation)), client.WithResponseTimeout(c.timeout()),
		client.WithStartup(startup), client.WithLink(lk), client.WithAutoEventPoll(cfg.AutoEventPoll),
		client.WithHandler(c), client.WithStateHandler(c.onState), client.WithMetrics(requests{c: c}),
	}
	opts = append(opts, c.polls()...)
	switch cfg.TimeSync {
	case "", "auto":
	case "lan":
		opts = append(opts, client.WithTimeSync(client.TimeSyncLAN))
	case "non-lan":
		opts = append(opts, client.WithTimeSync(client.TimeSyncNonLAN))
	case "clear":
		opts = append(opts, client.WithTimeSync(client.TimeSyncClearNeedTime))
	case "none":
		opts = append(opts, client.WithTimeSync(client.TimeSyncNone))
	default:
		return nil, fmt.Errorf("time synchronisation %q is not auto, lan, non-lan, clear or none", cfg.TimeSync)
	}
	if cfg.RequestAttempts > 1 {
		opts = append(opts, client.WithRetry(client.Retry{Attempts: cfg.RequestAttempts}))
	}
	if cfg.MaxFragment > 0 {
		opts = append(opts, client.WithMaxFragment(cfg.MaxFragment))
	}
	if cfg.MaxRequestFragment > 0 {
		opts = append(opts, client.WithMaxRequestFragment(cfg.MaxRequestFragment))
	}
	sa, err := secureAuth(cfg)
	if err != nil {
		return nil, err
	}
	return append(opts, sa...), nil
}

// macs: the Secure Authentication MAC algorithms by their settings name.
var macs = map[string]app.MACAlgorithm{
	"": app.MACHMACSHA256Trunc16, "hmac-sha256-16": app.MACHMACSHA256Trunc16, "hmac-sha256-8": app.MACHMACSHA256Trunc8,
	"hmac-sha1-10": app.MACHMACSHA1Trunc10, "hmac-sha1-8": app.MACHMACSHA1Trunc8,
}

// secureAuth: Secure Authentication v5 when an update key is set: session keys changed on connect and at the
// interval or count, critical requests' challenges answered, and aggressive mode when chosen.
func secureAuth(cfg Config) ([]client.Option, error) {
	k := strings.ReplaceAll(strings.TrimSpace(cfg.SaUpdateKey), " ", "")
	if k == "" {
		return nil, nil
	}
	key, err := hex.DecodeString(k)
	if err != nil || (len(key) != 16 && len(key) != 32) {
		return nil, errors.New("the update key is 32 or 64 hexadecimal digits (16 or 32 octets)")
	}
	mac, ok := macs[cfg.SaMac]
	if !ok {
		return nil, fmt.Errorf("MAC %q is not hmac-sha256-16, hmac-sha256-8, hmac-sha1-10 or hmac-sha1-8", cfg.SaMac)
	}
	if cfg.SaUser < 0 || cfg.SaUser > 65535 {
		return nil, errors.New("the Secure Authentication user is 1 to 65535")
	}
	opts := []client.Option{client.WithSecureAuthentication(secauth.User{Number: uint16(cfg.SaUser), UpdateKey: key, MAC: mac}),
		client.WithKeyChangeInterval(time.Duration(intOr(cfg.SaKeyChangeS, 900)) * time.Second)}
	if mac == app.MACHMACSHA256Trunc8 || mac == app.MACHMACSHA1Trunc8 {
		opts = append(opts, client.WithChallengeMACs(mac, app.MACHMACSHA256Trunc16, app.MACHMACSHA1Trunc10))
	}
	if cfg.SaKeyChangeCount > 0 {
		opts = append(opts, client.WithKeyChangeCount(uint32(cfg.SaKeyChangeCount)))
	}
	if cfg.SaAggressive {
		opts = append(opts, client.WithAggressiveMode())
	}
	return opts, nil
}

// transport is how one connection reaches its outstation.
type transport struct {
	addr    string
	opts    []client.Option
	where   string
	release func()
	failure func(err error, timeout time.Duration) error
	// line is the serial port a serial line is on now, for what it saw when a poll failed (nil: not a serial line).
	line *openedLine
}

// openedLine is the serial port a connection's line is on now (nil until opened), and what it saw.
type openedLine struct {
	mu    sync.Mutex
	port  serial.Port
	check serialtext.LineCheck
}

// note takes a poll's outcome: a failure comes back with what the port saw, in words.
func (o *openedLine) note(err error) error {
	o.mu.Lock()
	p := o.port
	o.mu.Unlock()
	return o.check.Note(p, err)
}

func transportOf(ctx context.Context, cfg *Config) (*transport, error) {
	silence := fmt.Sprintf("are its link address (%d) and the master's (%d) the device's?", intOr(cfg.OutstationAddress, 10), intOr(cfg.MasterAddress, 1))
	t := &transport{release: func() {}}
	t.failure = func(err error, timeout time.Duration) error {
		if errors.Is(err, dnp3.ErrTimeout) {
			return fmt.Errorf("the outstation at %s did not answer: %s", t.where, silence)
		}
		return fmt.Errorf("no outstation answered at %s within %s: %w", t.where, timeout, err)
	}
	port := func(def int) string {
		if cfg.Port == 0 {
			cfg.Port = def
		}
		return net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	}
	switch cfg.Transport {
	case "", "tcp":
		if strings.TrimSpace(cfg.Host) == "" {
			return nil, errors.New("the outstation's host is not set")
		}
		def := client.DefaultPort
		if cfg.TLS {
			def = client.DefaultTLSPort
		}
		t.addr = port(def)
		t.where = t.addr
		var tc *tls.Config
		if cfg.TLS {
			var err error
			if tc, err = tlsConfig(cfg, false); err != nil {
				return nil, err
			}
			t.opts = append(t.opts, client.WithTLS(tc))
		}
		if cfg.ListenPort > 0 {
			l, release, err := listen(cfg.ListenPort, tc)
			if err != nil {
				return nil, err
			}
			t.release = release
			t.opts = append(t.opts, client.WithDualEndpoint(l, allowFrom(cfg.Host)))
		}
	case "udp":
		if strings.TrimSpace(cfg.Host) == "" {
			return nil, errors.New("the outstation's host is not set")
		}
		t.addr = port(client.DefaultPort)
		t.where = "udp://" + t.addr
		opener := client.UDP(t.addr)
		if cfg.ListenPort > 0 {
			opener = client.UDPFrom(":"+strconv.Itoa(cfg.ListenPort), t.addr)
		}
		t.opts = append(t.opts, client.WithStream(opener))
	case "serial":
		if strings.TrimSpace(cfg.SerialPort) == "" {
			return nil, errors.New("the serial port is not set")
		}
		if _, err := cfg.Lines.Check(); err != nil {
			return nil, err
		}
		t.addr, t.where = cfg.SerialPort, cfg.SerialPort
		t.line = &openedLine{check: serialtext.LineCheck{Flow: serial.FlowControl(cfg.FlowControl)}}
		t.opts = append(t.opts, client.WithStream(serialLine(cfg, t.line)))
	case "listen":
		if cfg.ListenPort <= 0 || cfg.ListenPort > 65535 {
			return nil, errors.New("the port the outstation connects to is not set")
		}
		var tc *tls.Config
		if cfg.TLS {
			var err error
			if tc, err = tlsConfig(cfg, true); err != nil {
				return nil, err
			}
		}
		l, release, err := listen(cfg.ListenPort, tc)
		if err != nil {
			return nil, err
		}
		t.release = release
		t.addr = "outstation"
		t.where = fmt.Sprintf("port %d (the outstation connects)", cfg.ListenPort)
		t.opts = append(t.opts, client.WithStream(acceptFrom(l, cfg.Host)))
		t.failure = func(err error, _ time.Duration) error {
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("no outstation connected to %s yet", t.where)
			}
			return fmt.Errorf("the outstation that connected to %s: %w", t.where, err)
		}
	default:
		return nil, fmt.Errorf("transport %q is not tcp, udp, serial or listen", cfg.Transport)
	}
	return t, nil
}

// tlsConfig: the gateway's side of IEC 62351-3 — its certificate, and the CA the outstation's must chain to. As the
// listener (server) it asks the outstation for its certificate; as the dialer it checks the outstation's name.
func tlsConfig(cfg *Config, server bool) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.ServerName}
	if tc.ServerName == "" {
		tc.ServerName = cfg.Host
	}
	if strings.TrimSpace(cfg.CaPem) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(cfg.CaPem)) {
			return nil, errors.New("the CA is not a PEM certificate")
		}
		tc.RootCAs, tc.ClientCAs = pool, pool
	}
	if strings.TrimSpace(cfg.CertPem) != "" || strings.TrimSpace(cfg.KeyPem) != "" {
		cert, err := tls.X509KeyPair([]byte(cfg.CertPem), []byte(cfg.KeyPem))
		if err != nil {
			return nil, fmt.Errorf("the gateway's certificate and key: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	if server {
		if len(tc.Certificates) == 0 {
			return nil, errors.New("listening with TLS needs the gateway's certificate and key")
		}
		tc.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return tc, nil
}

// allowFrom: a connection the outstation makes is taken only from the configured host (any, when none is set).
func allowFrom(host string) func(net.Addr) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil
	}
	want := map[string]bool{host: true}
	if ips, err := net.LookupHost(host); err == nil {
		for _, ip := range ips {
			want[ip] = true
		}
	}
	return func(a net.Addr) bool {
		h, _, err := net.SplitHostPort(a.String())
		return err == nil && want[h]
	}
}

// acceptFrom: the outstation's connections on l, those from another host than the configured one closed.
func acceptFrom(l net.Listener, host string) client.StreamOpener {
	accept, allow := client.Accept(l), allowFrom(host)
	return func(ctx context.Context) (io.ReadWriteCloser, net.Addr, error) {
		for {
			s, a, err := accept(ctx)
			if err != nil || allow == nil || allow(a) {
				return s, a, err
			}
			_ = s.Close()
		}
	}
}

// A port the gateway listens on stays open between one connection and the next dial, so that an outstation
// connecting while the gateway redials is taken by the next connection; it closes a minute after its last user.
// Each connection sees it through its own view, whose Close ends only that connection's wait.
var (
	listenMu sync.Mutex
	open     = map[int]*shared{}
)

type shared struct {
	l     net.Listener
	conns chan net.Conn
	users int
	idle  *time.Timer
}

func (s *shared) run() {
	defer close(s.conns)
	for {
		c, err := s.l.Accept()
		if err != nil {
			return
		}
		s.conns <- c
	}
}

func listen(port int, tc *tls.Config) (net.Listener, func(), error) {
	listenMu.Lock()
	defer listenMu.Unlock()
	s := open[port]
	if s == nil {
		l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			return nil, nil, fmt.Errorf("cannot listen on port %d for the outstation: %w", port, err)
		}
		s = &shared{l: l, conns: make(chan net.Conn)}
		open[port] = s
		go s.run()
	}
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	s.users++
	v := &view{s: s, done: make(chan struct{})}
	v.release = func() {
		listenMu.Lock()
		defer listenMu.Unlock()
		if s.users--; s.users == 0 {
			s.idle = time.AfterFunc(time.Minute, func() {
				listenMu.Lock()
				defer listenMu.Unlock()
				if s.users == 0 && open[port] == s {
					delete(open, port)
					_ = s.l.Close()
				}
			})
		}
	}
	var l net.Listener = v
	if tc != nil {
		l = tls.NewListener(v, tc)
	}
	return l, func() { _ = v.Close() }, nil
}

// view is one connection's side of a shared port.
type view struct {
	s       *shared
	done    chan struct{}
	once    sync.Once
	release func()
}

func (v *view) Accept() (net.Conn, error) {
	select {
	case c, ok := <-v.s.conns:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-v.done:
		return nil, net.ErrClosed
	}
}

func (v *view) Close() error {
	v.once.Do(func() { close(v.done); v.release() })
	return nil
}

func (v *view) Addr() net.Addr { return v.s.l.Addr() }

// line is the connection's serial line.
func (cfg *Config) line() SerialLine {
	return SerialLine{Port: cfg.SerialPort, BaudRate: cfg.BaudRate, DataBits: cfg.DataBits, Parity: cfg.Parity, StopBits: cfg.StopBits,
		Lines: cfg.Lines}
}

// serialConfig is the port layer's config for a serial line: its settings, flow control and RS-485 mode.
func serialConfig(l SerialLine) *serial.Config {
	sc := &serial.Config{Address: l.Port, BaudRate: serial.BaudRate(nonZero(l.BaudRate, 9600)),
		DataBits: serial.DataBits(nonZero(l.DataBits, 8)), StopBits: serial.StopBits1, Parity: serial.ParityNone,
		Timeout: 200 * time.Millisecond}
	switch l.Parity {
	case "even":
		sc.Parity = serial.ParityEven
	case "odd":
		sc.Parity = serial.ParityOdd
	}
	if l.StopBits == 2 {
		sc.StopBits = serial.StopBits2
	}
	l.Lines.Apply(sc)
	return sc
}

// serialLine opens the serial port for each connection, and keeps it in line.
func serialLine(cfg *Config, line *openedLine) client.StreamOpener {
	return func(context.Context) (io.ReadWriteCloser, net.Addr, error) {
		p, err := OpenSerial(cfg.line())
		if q, ok := p.(quietPort); ok {
			line.mu.Lock()
			line.port = q.Port
			line.mu.Unlock()
		}
		return p, nil, err
	}
}

// SerialLine is a serial port and its settings (0 or "" take 9600 baud, 8 data bits, no parity, 1 stop bit), with its
// flow control and RS-485 mode.
type SerialLine struct {
	Port     string `json:"port"`
	BaudRate int    `json:"baudRate"`
	DataBits int    `json:"dataBits"`
	Parity   string `json:"parity"`
	StopBits int    `json:"stopBits"`
	serialtext.Lines
}

// OpenSerial opens a serial port as a DNP3 byte stream: a read waits until bytes arrive, and Close ends it.
func OpenSerial(l SerialLine) (io.ReadWriteCloser, error) {
	sc := serialConfig(l)
	p, err := serial.Open(sc)
	if err != nil {
		return nil, fmt.Errorf("cannot open the serial port %s (does it exist, and is another program using it?): %w", l.Port, err)
	}
	return quietPort{p}, nil
}

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// quietPort is a serial port whose read that finds nothing within its timeout returns 0 bytes and no error: the
// reader loops, and Close ends it.
type quietPort struct{ serial.Port }

func (q quietPort) Read(b []byte) (int, error) {
	for {
		n, err := q.Port.Read(b)
		if errors.Is(err, os.ErrDeadlineExceeded) && n == 0 {
			continue
		}
		return n, err
	}
}
