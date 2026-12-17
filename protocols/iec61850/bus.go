// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-iec61850/l2"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-iec61850/scl"
)

// busConfig is how a GOOSE or Sampled Values subscriber hears its publishers: raw Ethernet frames on one of the
// gateway's interfaces (Linux; the driver holds CAP_NET_RAW for it), or R-GOOSE / R-SV over UDP (IEC TR 61850-90-5,
// signed with HMAC-SHA256), on any operating system.
type busConfig struct {
	Transport string `json:"transport"` // ethernet, udp
	Interface string `json:"interface"`
	// Promiscuous takes every frame the interface sees, not only the multicast groups the publishers send to.
	Promiscuous bool `json:"promiscuous"`

	Listen         string `json:"listen"` // udp: the local address and port (":102" unless set)
	Group          string `json:"group"`  // udp: a multicast group to join
	KeyID          int    `json:"keyId"`
	Key            string `json:"key"` // hex, at least 16 octets
	MAC            string `json:"mac"` // hmac-sha256-80, hmac-sha256-128, hmac-sha256-256
	AllowUnsecured bool   `json:"allowUnsecured"`
	AllowedSenders string `json:"allowedSenders"` // address prefixes, comma separated
	// ReplayResetS: a publisher silent this long may start its message numbers again (a restart); 0: only with a new
	// key. Absent: 10 s.
	ReplayResetS *int `json:"replayResetS"`

	// SilenceMs: the link is up once a publisher is heard, and down when none is heard this long (0: the protocol's).
	SilenceMs int `json:"silenceMs"`

	AppIDs           string `json:"appIds"` // comma separated, hex (0x1001) or decimal; empty: any
	AcceptSimulation bool   `json:"acceptSimulation"`

	// SCL is the publishers' configuration (an SCD, or their CIDs): their control blocks are subscribed to and checked
	// against it, and their members named and typed from it.
	SCL string `json:"scl"`
}

func (b busConfig) check() error {
	switch b.Transport {
	case "", "ethernet":
		if strings.TrimSpace(b.Interface) == "" {
			return errors.New("the connection has no network interface (ip link show lists them, e.g. eth0)")
		}
		if runtime.GOOS == "windows" {
			return errors.New("GOOSE and Sampled Values over Ethernet need a Linux gateway (raw Ethernet); on Windows use R-GOOSE / R-SV over UDP")
		}
	case "udp":
		if b.KeyID == 0 && !b.AllowUnsecured {
			return errors.New("R-GOOSE / R-SV needs the publishers' key (its key ID and material), or unsigned messages allowed")
		}
	default:
		return fmt.Errorf("transport %q is not ethernet or udp", b.Transport)
	}
	if b.ReplayResetS != nil && (*b.ReplayResetS < 0 || *b.ReplayResetS > 86400) {
		return errors.New("a restarted publisher is accepted after 0 to 86400 s")
	}
	if b.SilenceMs < 0 || b.SilenceMs > 3600000 {
		return errors.New("the silence before the link is down is 0 to 3600000 ms")
	}
	if _, err := b.appIDs(); err != nil {
		return err
	}
	return nil
}

func (b busConfig) appIDs() ([]uint16, error) {
	var out []uint16
	for _, f := range strings.FieldsFunc(b.AppIDs, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.ParseUint(f, 0, 16)
		if err != nil {
			return nil, fmt.Errorf("APPID %q is not a number 0 to 0xFFFF (0x1001 or 4097)", f)
		}
		out = append(out, uint16(n))
	}
	return out, nil
}

// opener opens a subscriber's bus from its settings.
type opener func(b busConfig, si rsession.SessionID, etherType uint16, multicast []l2.MAC) (l2.Transport, error)

// or: the opener, else the gateway's own (busConfig.open), bound to the settings.
func (o opener) or(b busConfig) func(rsession.SessionID, uint16, []l2.MAC) (l2.Transport, error) {
	if o == nil {
		return b.open
	}
	return func(si rsession.SessionID, et uint16, mc []l2.MAC) (l2.Transport, error) { return o(b, si, et, mc) }
}

// open opens the transport: an AF_PACKET socket on the interface for these EtherTypes, or a UDP session transport.
func (b busConfig) open(si rsession.SessionID, etherType uint16, multicast []l2.MAC) (l2.Transport, error) {
	if b.Transport == "udp" {
		return b.openUDP(si)
	}
	t, err := l2.Open(strings.TrimSpace(b.Interface), l2.TransportOptions{EtherTypes: []uint16{etherType}, Promiscuous: b.Promiscuous, Multicast: multicast})
	switch {
	case errors.Is(err, l2.ErrPermission):
		return nil, fmt.Errorf("%w (raw Ethernet needs CAP_NET_RAW, which the gateway gives its IEC 61850 driver: on Linux its service holds it, in Docker add cap_add NET_RAW)", err)
	case errors.Is(err, l2.ErrUnsupportedPlatform):
		return nil, fmt.Errorf("%w: GOOSE and Sampled Values over Ethernet need a Linux gateway; use R-GOOSE / R-SV over UDP", err)
	case errors.Is(err, l2.ErrInterfaceNotFound):
		return nil, fmt.Errorf("%w: %q (ip link show lists the gateway's interfaces)", err, b.Interface)
	}
	return t, err
}

// The UDP sockets the subscribers listen on, shared by every connection of this process with the same settings (a
// browse opens a second connection while the first holds the port): each gets every frame.
var (
	udpMu     sync.Mutex
	udpShared = map[string]*sharedUDP{}
)

type sharedUDP struct {
	key   string // the settings it was opened with
	t     *rsession.Transport
	ports map[*udpPort]bool
	stop  context.CancelFunc
}

type udpFrame struct {
	b    []byte
	from netip.AddrPort
}

// udpPort is one connection's share of a UDP socket (an l2.Transport and l2.SourceReceiver).
type udpPort struct {
	s    *sharedUDP
	addr string
	in   chan udpFrame
	done chan struct{}
	once sync.Once
}

func (p *udpPort) Send([]byte) error { return errors.New("a subscriber sends nothing") }

func (p *udpPort) Recv(ctx context.Context) ([]byte, error) {
	b, _, err := p.RecvFrom(ctx)
	return b, err
}

func (p *udpPort) RecvFrom(ctx context.Context) ([]byte, netip.AddrPort, error) {
	select {
	case f := <-p.in:
		return f.b, f.from, nil
	case <-p.done:
		return nil, netip.AddrPort{}, l2.ErrClosed
	case <-ctx.Done():
		return nil, netip.AddrPort{}, ctx.Err()
	}
}

func (p *udpPort) HardwareAddr() l2.MAC { return p.s.t.HardwareAddr() }

func (p *udpPort) Close() error {
	p.once.Do(func() {
		close(p.done)
		udpMu.Lock()
		defer udpMu.Unlock()
		delete(p.s.ports, p)
		if len(p.s.ports) == 0 {
			p.s.stop()
			_ = p.s.t.Close()
			delete(udpShared, p.addr)
		}
	})
	return nil
}

func (b busConfig) openUDP(si rsession.SessionID) (l2.Transport, error) {
	listen := strings.TrimSpace(b.Listen)
	if listen == "" {
		listen = ":102"
	}
	reset := -1
	if b.ReplayResetS != nil {
		reset = *b.ReplayResetS
	}
	key := fmt.Sprintf("%d|%s|%s|%d|%s|%s|%v|%s|%d", si, b.Group, b.Interface, b.KeyID, b.Key, b.MAC, b.AllowUnsecured, b.AllowedSenders, reset)
	udpMu.Lock()
	defer udpMu.Unlock()
	s := udpShared[listen]
	if s != nil && s.key != key {
		return nil, fmt.Errorf("another connection already listens on %s with other settings", listen)
	}
	if s == nil {
		t, err := b.newUDP(si, listen)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		s = &sharedUDP{key: key, t: t, ports: map[*udpPort]bool{}, stop: cancel}
		udpShared[listen] = s
		go s.fanOut(ctx)
	}
	p := &udpPort{s: s, addr: listen, in: make(chan udpFrame, 1024), done: make(chan struct{})}
	s.ports[p] = true
	return p, nil
}

// fanOut hands every frame received to each connection sharing the socket (a connection that falls behind loses it).
func (s *sharedUDP) fanOut(ctx context.Context) {
	for {
		b, from, err := s.t.RecvFrom(ctx)
		if err != nil {
			udpMu.Lock()
			for p := range s.ports {
				p.once.Do(func() { close(p.done) })
			}
			udpMu.Unlock()
			return
		}
		udpMu.Lock()
		for p := range s.ports {
			select {
			case p.in <- udpFrame{b: slices.Clone(b), from: from}:
			default:
			}
		}
		udpMu.Unlock()
	}
}

func (b busConfig) newUDP(si rsession.SessionID, listen string) (*rsession.Transport, error) {
	cfg := rsession.Config{SI: si, Insecure: b.AllowUnsecured, Interface: strings.TrimSpace(b.Interface)}
	if strings.HasPrefix(listen, ":") {
		listen = "0.0.0.0" + listen
	}
	ap, err := netip.ParseAddrPort(listen)
	if err != nil {
		return nil, fmt.Errorf("listen address %q is not address:port (0.0.0.0:102)", b.Listen)
	}
	cfg.LocalAddr = ap
	if g := strings.TrimSpace(b.Group); g != "" {
		ga, err := netip.ParseAddr(g)
		if err != nil || !ga.IsMulticast() {
			return nil, fmt.Errorf("group %q is not a multicast address (239.192.0.1)", b.Group)
		}
		cfg.Groups = []netip.Addr{ga}
	}
	for _, f := range strings.FieldsFunc(b.AllowedSenders, func(r rune) bool { return r == ',' || r == ' ' }) {
		p, err := netip.ParsePrefix(f)
		if err != nil {
			a, aerr := netip.ParseAddr(f)
			if aerr != nil {
				return nil, fmt.Errorf("allowed sender %q is not an address or prefix (10.0.0.0/24)", f)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		cfg.AllowedSenders = append(cfg.AllowedSenders, p)
	}
	if b.KeyID != 0 {
		material, err := hex.DecodeString(strings.TrimSpace(b.Key))
		if err != nil {
			return nil, errors.New("the key is the key material in hex")
		}
		alg := map[string]rsession.MACAlgorithm{"": rsession.MACHMACSHA256_128, "hmac-sha256-80": rsession.MACHMACSHA256_80,
			"hmac-sha256-128": rsession.MACHMACSHA256_128, "hmac-sha256-256": rsession.MACHMACSHA256_256}
		m, ok := alg[b.MAC]
		if !ok {
			return nil, fmt.Errorf("signature %q is not hmac-sha256-80, hmac-sha256-128 or hmac-sha256-256", b.MAC)
		}
		ring, err := rsession.NewKeyRing(rsession.Key{ID: uint32(b.KeyID), Material: material, MAC: m})
		if err != nil {
			return nil, fmt.Errorf("the key: %w", err)
		}
		cfg.Keys = ring
	}
	// A restarted publisher starts its SPDU numbers again: accepted after it has been silent this long.
	reset := 10
	if b.ReplayResetS != nil {
		reset = *b.ReplayResetS
	}
	cfg.ReplayResetAfter = time.Duration(reset) * time.Second
	t, err := rsession.Open(cfg)
	if err != nil {
		return nil, fmt.Errorf("R-GOOSE / R-SV on %s: %w", listen, err)
	}
	return t, nil
}

// sclOf parses a subscriber's SCL file (nil when it has none).
func sclOf(text string) (*scl.SCL, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	return parseSCL(text)
}

func (b busConfig) silence(def time.Duration) time.Duration {
	if b.SilenceMs > 0 {
		return time.Duration(b.SilenceMs) * time.Millisecond
	}
	return def
}

// hearing is a subscriber's link: up once anything is heard, failed when nothing is heard for the silence.
type hearing struct {
	mu       sync.Mutex
	last     time.Time
	heard    chan struct{}
	heardOne sync.Once
	failed   chan error
	failOnce sync.Once
	done     chan struct{}
}

func newHearing() *hearing {
	return &hearing{heard: make(chan struct{}), failed: make(chan error, 1), done: make(chan struct{})}
}

func (h *hearing) hear(at time.Time) {
	h.mu.Lock()
	h.last = at
	h.mu.Unlock()
	h.heardOne.Do(func() { close(h.heard) })
}

func (h *hearing) fail(err error) { h.failOnce.Do(func() { h.failed <- err }) }

// waitFirst waits for the first message within the silence, then watches for one as long.
func (h *hearing) waitFirst(ctx context.Context, silence time.Duration, what string) error {
	select {
	case <-h.heard:
	case <-time.After(silence):
		return fmt.Errorf("nothing heard %s in %v", what, silence)
	case <-ctx.Done():
		return ctx.Err()
	}
	go func() {
		t := time.NewTicker(min(silence/4, time.Second))
		defer t.Stop()
		for {
			select {
			case <-h.done:
				return
			case <-t.C:
				h.mu.Lock()
				quiet := time.Since(h.last)
				h.mu.Unlock()
				if quiet > silence {
					h.fail(fmt.Errorf("nothing heard %s for %v", what, quiet.Round(time.Millisecond)))
					return
				}
			}
		}
	}()
	return nil
}

func (h *hearing) stop() {
	select {
	case <-h.done:
	default:
		close(h.done)
	}
}
