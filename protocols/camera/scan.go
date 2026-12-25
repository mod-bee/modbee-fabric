// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// usualPorts are where cameras answer, the likeliest of each kind first: the first two are asked of every address
// before the rest.
var usualPorts = []doorway{{554, overRTSP}, {80, overHTTP}, {8554, overRTSP}, {8000, overHTTP}, {8080, overHTTP}, {8899, overHTTP}, {2020, overHTTP}, {443, overHTTPS}, {10554, overRTSP}}

// speech is what is asked at a port: ONVIF, over HTTP or HTTPS, or RTSP.
type speech int

const (
	overHTTP speech = iota // the first of these is preferred where a camera has several
	overHTTPS
	overRTSP
)

// doorway is a port to try, and as what.
type doorway struct {
	port int
	as   speech
}

const (
	maxAddresses = 4096
	maxPorts     = 16 // extra ones
	wideNetwork  = 22 // a network of the gateway's larger than this is asked around the gateway's own address only

	dialsAtOnce = 128
	dialWait    = 450 * time.Millisecond // an address on the gateway's networks answers in a few
	dialPace    = 2 * time.Millisecond   // between two connections: a small router keeps each for a while
	asksAtOnce  = 32
	looksAtOnce = 16

	defaultSearch = 10 * time.Second
	longestSearch = 2 * time.Minute
)

// The ways to search.
const (
	searchAnswer = "answer" // cameras that answer a search
	searchRange  = "range"  // every address of a range is asked
	searchBoth   = "both"
)

// searching are the settings of a search. All may be blank.
type searching struct {
	Search   string          `json:"search"`
	Range    string          `json:"range"`
	Ports    json.RawMessage `json:"ports"`
	User     string          `json:"user"`
	Password string          `json:"password"`

	ports []int
}

func parseSearch(configJSON string) (searching, error) {
	var s searching
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &s); err != nil {
			return s, errors.New("the search's settings are not read: the way to search, the range, the user and the password are texts")
		}
	}
	s.Search, s.Range, s.User = strings.TrimSpace(s.Search), strings.TrimSpace(s.Range), strings.TrimSpace(s.User)
	switch s.Search {
	case "":
		s.Search = searchAnswer
		if s.Range != "" {
			s.Search = searchRange
		}
	case searchAnswer, searchRange, searchBoth:
	default:
		return s, fmt.Errorf("%q is not a way to search for cameras (answer, range, both)", s.Search)
	}
	if s.User == "" && s.Password != "" {
		return s, errors.New("a password needs its user: set the user name of the cameras' account")
	}
	// A number, a text (8081, 9554) or a list.
	text := strings.Trim(string(s.Ports), "[]")
	if text == "null" {
		text = ""
	}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("\", ;", r) }) {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > 65535 {
			return s, fmt.Errorf("%q is not a port (1 to 65535, several with commas between)", tidy(f))
		}
		if !slices.Contains(s.ports, n) {
			s.ports = append(s.ports, n)
		}
	}
	if len(s.ports) > maxPorts {
		return s, fmt.Errorf("%d extra ports are too many for one search: at most %d", len(s.ports), maxPorts)
	}
	return s, nil
}

// doorways are the usual ports and the extra ones, which are tried each way.
func (s searching) doorways(usual []doorway) []doorway {
	out := slices.Clone(usual)
	for _, p := range s.ports {
		for _, d := range []doorway{{p, overHTTP}, {p, overRTSP}, {p, overHTTPS}} {
			if !slices.Contains(out, d) {
				out = append(out, d)
			}
		}
	}
	return out
}

func numberOf(a netip.Addr) uint32 { b := a.As4(); return binary.BigEndian.Uint32(b[:]) }

func ipOf(n uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], n)
	return netip.AddrFrom4(b)
}

// span is a range of addresses, both ends in it.
type span struct{ from, to uint32 }

// spanOf is a network without its own and its broadcast address.
func spanOf(p netip.Prefix) span {
	from := numberOf(p.Masked().Addr())
	to := from | uint32(1<<(32-p.Bits())-1)
	if p.Bits() <= 30 {
		from, to = from+1, to-1
	}
	return span{from, to}
}

// parseRange reads networks (192.168.1.0/24), ranges (192.168.1.10-192.168.1.50 or 192.168.1.10-50) and addresses with
// commas between.
func parseRange(text string) ([]span, error) {
	var out []span
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == '\n' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		wrong := fmt.Errorf("%q is not a range of IPv4 addresses: write a network (192.168.1.0/24), a first and a last address (192.168.1.10-192.168.1.50) or one address (192.168.1.64), several with commas between", tidy(part))
		if strings.Contains(part, "/") {
			p, err := netip.ParsePrefix(part)
			if err != nil || !p.Addr().Is4() {
				return nil, wrong
			}
			out = append(out, spanOf(p))
			continue
		}
		first, last, two := strings.Cut(strings.ReplaceAll(part, "–", "-"), "-")
		a, err := netip.ParseAddr(strings.TrimSpace(first))
		if err != nil || !a.Is4() {
			return nil, wrong
		}
		b := a
		if last = strings.TrimSpace(last); two {
			if !strings.Contains(last, ".") {
				last = a.String()[:strings.LastIndex(a.String(), ".")+1] + last
			}
			if b, err = netip.ParseAddr(last); err != nil || !b.Is4() {
				return nil, wrong
			}
			if b.Less(a) {
				return nil, fmt.Errorf("the range %q ends before it begins", tidy(part))
			}
		}
		out = append(out, span{numberOf(a), numberOf(b)})
	}
	return out, nil
}

// addresses are those of the ranges, each once, in order; too many are an error.
func addresses(spans []span) ([]netip.Addr, error) {
	slices.SortFunc(spans, func(a, b span) int { return int(int64(a.from) - int64(b.from)) })
	var joined []span
	total := uint64(0)
	for _, s := range spans {
		if n := len(joined); n > 0 && uint64(s.from) <= uint64(joined[n-1].to) {
			joined[n-1].to = max(joined[n-1].to, s.to)
			continue
		}
		joined = append(joined, s)
	}
	for _, s := range joined {
		total += uint64(s.to) - uint64(s.from) + 1
	}
	if total > maxAddresses {
		all, most := strconv.FormatUint(total, 10), strconv.Itoa(maxAddresses)
		return nil, problem(problemRange, "", "the range has "+all+" addresses, and one search asks at most "+most+": search a part of it (192.168.1.0/24 has 254)", "count", all, "most", most)
	}
	out := make([]netip.Addr, 0, total)
	for _, s := range joined {
		for n := uint64(s.from); n <= uint64(s.to); n++ {
			if a := ipOf(uint32(n)); !a.IsUnspecified() && !a.IsMulticast() && n != 1<<32-1 {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// notPhysical are how the interfaces of containers, virtual machines and tunnels are named.
var notPhysical = []string{"docker", "br-", "veth", "virbr", "lxc", "lxdbr", "podman", "cni", "flannel", "cali", "kube", "vmnet", "vboxnet", "tun", "tap", "wg", "ppp", "zt", "utun", "ts", "vethernet"}

// ownNetworks are the IPv4 networks of the gateway's own interfaces, each with the gateway's address in it.
func ownNetworks() ([]netip.Prefix, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 ||
			slices.ContainsFunc(notPhysical, func(p string) bool { return strings.HasPrefix(strings.ToLower(i.Name), p) }) {
			continue
		}
		list, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range list {
			if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && !p.Addr().IsLinkLocalUnicast() {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// around are the addresses to ask on the gateway's own networks, less the gateway's.
func around(own []netip.Prefix) ([]netip.Addr, error) {
	var spans []span
	for _, p := range own {
		bits := p.Bits()
		if bits < wideNetwork {
			bits = 24
		}
		spans = append(spans, spanOf(netip.PrefixFrom(p.Addr(), bits)))
	}
	if len(spans) == 0 {
		return nil, errors.New("the gateway is on no network of its own to search: set the range (192.168.1.0/24)")
	}
	list, err := addresses(spans)
	return slices.DeleteFunc(list, func(a netip.Addr) bool {
		return slices.ContainsFunc(own, func(p netip.Prefix) bool { return p.Addr() == a })
	}), err
}

// dialer opens one connection.
type dialer func(ctx context.Context, address string) (net.Conn, error)

func dialTCP(ctx context.Context, address string) (net.Conn, error) {
	return (&net.Dialer{KeepAlive: -1}).DialContext(ctx, "tcp4", address)
}

// host is one address asked.
type host struct {
	addr netip.Addr

	mu      sync.Mutex
	alive   bool // it answered, be it with a refusal
	missed  bool // a port was not asked
	answers []doorway
}

// scan asks each address on each port, and hands over those that answer as a camera.
type scan struct {
	hosts []*host
	doors []doorway
	dial  dialer

	asked    atomic.Int64 // connections tried
	nowhere  atomic.Int64 // of those, to a network the gateway has no route to
	finished int          // addresses asked on every port, once run has returned
}

// run asks until all is asked or ctx ends. `ready` gets each address when its last port was asked.
func (s *scan) run(ctx context.Context, ready func(*host)) {
	first := min(2, len(s.doors))
	s.round(ctx, s.hosts, s.doors[:first])
	var alive, silent []*host
	for _, h := range s.hosts {
		if h.alive {
			alive = append(alive, h)
		} else {
			silent = append(silent, h)
		}
	}
	for _, part := range [][]*host{alive, silent} {
		s.round(ctx, part, s.doors[first:])
		for _, h := range part {
			if !h.missed {
				s.finished++
			}
			slices.SortFunc(h.answers, func(a, b doorway) int { return slices.Index(s.doors, a) - slices.Index(s.doors, b) })
			ready(h)
		}
	}
}

// round asks some ports of some addresses, port by port, so that no address gets them all at once.
func (s *scan) round(ctx context.Context, hosts []*host, doors []doorway) {
	type job struct {
		h *host
		d []doorway // the same port, as what it is asked
	}
	var byPort [][]doorway
	for _, d := range doors {
		if i := slices.IndexFunc(byPort, func(e []doorway) bool { return e[0].port == d.port }); i >= 0 {
			byPort[i] = append(byPort[i], d)
		} else {
			byPort = append(byPort, []doorway{d})
		}
	}
	jobs := make(chan job)
	asks := make(chan struct{}, asksAtOnce)
	var dials, all sync.WaitGroup
	for range min(dialsAtOnce, len(hosts)*len(byPort)) {
		dials.Go(func() {
			for j := range jobs {
				open, alive, tried := s.knock(ctx, j.h, j.d[0].port)
				j.h.mu.Lock()
				j.h.alive = j.h.alive || alive
				j.h.missed = j.h.missed || !tried
				j.h.mu.Unlock()
				if !open {
					continue
				}
				all.Go(func() {
					select {
					case asks <- struct{}{}:
						defer func() { <-asks }()
					case <-ctx.Done():
						j.h.miss()
						return
					}
					for _, d := range j.d {
						if d.speaks(ctx, j.h.addr) {
							j.h.mu.Lock()
							j.h.answers = append(j.h.answers, d)
							j.h.mu.Unlock()
							break // a port is one thing
						} else if ctx.Err() != nil {
							j.h.miss()
						}
					}
				})
			}
		})
	}
	pace := time.NewTicker(dialPace)
	defer pace.Stop()
	for _, d := range byPort {
		for _, h := range hosts {
			select {
			case <-ctx.Done():
				h.miss()
				continue
			case <-pace.C:
			}
			select {
			case <-ctx.Done():
				h.miss()
			case jobs <- job{h, d}:
			}
		}
	}
	close(jobs)
	dials.Wait()
	all.Wait()
}

func (h *host) miss() {
	h.mu.Lock()
	h.missed = true
	h.mu.Unlock()
}

// knock connects to a port and closes. `tried` is false where the search ended, or the gateway could not try.
func (s *scan) knock(ctx context.Context, h *host, port int) (open, alive, tried bool) {
	dctx, cancel := context.WithTimeout(ctx, dialWait)
	defer cancel()
	c, err := s.dial(dctx, netip.AddrPortFrom(h.addr, uint16(port)).String())
	if err == nil {
		_ = c.Close()
	}
	if ctx.Err() != nil && err != nil {
		return false, false, false
	}
	s.asked.Add(1)
	switch {
	case err == nil:
		return true, true, true
	case errors.Is(err, syscall.ECONNREFUSED):
		return false, true, true
	case errors.Is(err, syscall.ENETUNREACH):
		s.nowhere.Add(1)
	case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE), errors.Is(err, syscall.EADDRNOTAVAIL):
		return false, false, false
	}
	return false, false, true
}

// speaks: what listens there answers as a camera does. Neither question needs a sign-in.
func (d doorway) speaks(ctx context.Context, addr netip.Addr) bool {
	at := netip.AddrPortFrom(addr, uint16(d.port)).String()
	ctx, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	switch d.as {
	case overRTSP:
		return Config{TimeoutMs: int(askWait / time.Millisecond)}.rtspAlive(ctx, "rtsp://"+at+"/") == nil
	case overHTTPS:
		return speaksONVIF(ctx, "https://"+at+devicePath)
	}
	return speaksONVIF(ctx, "http://"+at+devicePath)
}

// speaksONVIF asks for the device's time. Whatever is said counts, a fault too, when it is in ONVIF's own names: a web
// page of something else, or another SOAP service, is none.
func speaksONVIF(ctx context.Context, address string) bool {
	body := askOpenly(ctx, address, "GetSystemDateAndTime")
	return body.at("GetSystemDateAndTimeResponse") != nil || body.at("Fault") != nil
}

// deviceID asks for what tells a device apart from every other: its endpoint reference, the id it also answers a search
// with. "" where it does not say.
func deviceID(ctx context.Context, address string) string {
	return plainID(askOpenly(ctx, address, "GetEndpointReference").str("GetEndpointReferenceResponse", "GUID"))
}

// plainID is an endpoint reference without the ways it is written: urn:uuid:1419D68A-…, uuid:1419d68a-…
func plainID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.TrimPrefix(strings.TrimPrefix(s, "urn:"), "uuid:")
}

// openly asks what a device tells anyone. It never carries a sign-in, so whose certificate an HTTPS device shows is not
// looked at: cameras mostly sign their own, and a sign-in goes by a client that checks (newClient).
var openly = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, // #nosec G402 -- as said
	DialContext: (&net.Dialer{}).DialContext, DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10}

// askOpenly sends one request of the device service without a sign-in and gives the answer's body; nil where it is not
// one of ONVIF's.
func askOpenly(ctx context.Context, address, name string) *node {
	r := op(nil, nsDevice, name, "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="`+nsSOAP+`"><s:Body>`+r.body+`</s:Body></s:Envelope>`))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", `application/soap+xml; charset=utf-8; action="`+r.action+`"`)
	req.Header.Set("User-Agent", "ModBee")
	res, err := openly.RoundTrip(req) // no redirect is followed
	if err != nil {
		return nil
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil || !strings.Contains(string(raw), "www.onvif.org/ver") {
		return nil
	}
	root, err := parse(raw)
	if err != nil || root.name != "Envelope" {
		return nil
	}
	return root.at("Body")
}
