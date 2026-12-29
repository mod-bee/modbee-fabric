// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"

	"github.com/mod-bee/modbee-fabric/netprobe"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// WS-Discovery (the version of April 2005, which ONVIF uses): a question to a multicast group, answered by each
// device to whoever asked.
const (
	nsDiscovery = "http://schemas.xmlsoap.org/ws/2005/04/discovery"
	nsWSA2004   = "http://schemas.xmlsoap.org/ws/2004/08/addressing"
	nsNetwork   = "http://www.onvif.org/ver10/network/wsdl"
	scopePrefix = "onvif://www.onvif.org/"
	maxFound    = 2048 // cameras kept of one search
)

// discoveryGroup is where a search is sent.
var discoveryGroup = netip.MustParseAddrPort("239.255.255.250:3702")

// reply is one datagram that came back, and from where.
type reply struct {
	from netip.Addr
	raw  []byte
}

// prober sends the questions on every network and hands each answer to got until ctx ends.
type prober func(ctx context.Context, questions [][]byte, got func(reply)) error

// searchWindow is how long a search collects answers: a device waits up to half a second before it answers, and the
// questions are sent twice.
func searchWindow(ctx context.Context) time.Duration {
	w := 4 * time.Second
	if d, ok := ctx.Deadline(); ok {
		w = min(w, time.Until(d)/2)
	}
	return max(w, 300*time.Millisecond)
}

// multicast asks on each of the machine's networks by a socket of its own.
func multicast(ctx context.Context, questions [][]byte, got func(reply)) error {
	ifs, err := net.Interfaces()
	if err != nil {
		return err
	}
	var socks []*net.UDPConn
	var last error
	for i := range ifs {
		if ifs[i].Flags&net.FlagUp == 0 || ifs[i].Flags&net.FlagMulticast == 0 || ifs[i].Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifs[i].Addrs()
		if err != nil {
			last = err
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: n.IP})
			if err == nil {
				if err = ipv4.NewPacketConn(s).SetMulticastInterface(&ifs[i]); err != nil {
					_ = s.Close()
				}
			}
			if err != nil {
				last = err
				continue
			}
			socks = append(socks, s)
		}
	}
	if len(socks) == 0 {
		if last != nil {
			return last
		}
		return errors.New("the gateway is on no network cameras could be looked for on")
	}
	return exchange(ctx, socks, discoveryGroup, questions, got)
}

// exchange sends the questions from each socket, twice, and reads what comes back until ctx ends. It closes them.
func exchange(ctx context.Context, socks []*net.UDPConn, to netip.AddrPort, questions [][]byte, got func(reply)) error {
	var wg sync.WaitGroup
	for _, s := range socks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 64<<10)
			for {
				n, from, err := s.ReadFromUDPAddrPort(buf)
				if err != nil {
					if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
						return
					}
					select { // a refusal some system hands on from another machine
					case <-ctx.Done():
						return
					case <-time.After(10 * time.Millisecond):
						continue
					}
				}
				got(reply{from: from.Addr().Unmap(), raw: append([]byte(nil), buf[:n]...)})
			}
		}()
	}
	sent := 0
	var last error
	for round := range 2 {
		if round > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
		for _, s := range socks {
			for _, q := range questions {
				if _, err := s.WriteToUDPAddrPort(q, to); err != nil {
					last = err
					continue
				}
				sent++
			}
		}
	}
	if sent > 0 {
		<-ctx.Done()
		last = nil
	}
	for _, s := range socks {
		_ = s.Close()
	}
	wg.Wait()
	return last
}

// question is a Probe for one device type.
func question(prefix, ns, kind string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="` + nsSOAP + `" xmlns:a="` + nsWSA2004 + `" xmlns:d="` + nsDiscovery + `"><s:Header><a:MessageID>` +
		messageID() + `</a:MessageID><a:ReplyTo><a:Address>` + nsWSA2004 + `/role/anonymous</a:Address></a:ReplyTo><a:To s:mustUnderstand="1">urn:schemas-xmlsoap-org:ws:2005:04:discovery</a:To><a:Action s:mustUnderstand="1">` +
		nsDiscovery + `/Probe</a:Action></s:Header><s:Body><d:Probe><d:Types xmlns:` + prefix + `="` + ns + `">` + prefix + `:` + kind + `</d:Types></d:Probe></s:Body></s:Envelope>`)
}

// found is one camera a search found.
type found struct {
	id, host, path     string
	port               int
	https              bool
	name, maker, model string
	serial             string // told to a sign-in only by most

	rtsp    bool // it has no ONVIF: it is reached by its streams' addresses
	heard   bool // it answered the search
	asked   bool // its address was asked
	how     outcome
	streams []stream // the main one first
	pair    bool     // the second is the small one (rtsp)
	asks    []string // the paths that are there and ask for a sign-in (rtsp)
	user    string   // the user the camera took
}

// Discover finds cameras: those that answer a search on the gateway's networks, those at the addresses of a range, or
// both (searching). Each camera is answered once, as the settings that reach it, with its streams where they are known.
func (p *Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	s, err := parseSearch(req.GetConfigJson())
	if err != nil {
		return err
	}
	var hosts []*host
	if s.Search != searchAnswer {
		if hosts, err = p.hosts(s); err != nil {
			return err
		}
	}
	limit := time.Duration(req.GetTimeoutMs()) * time.Millisecond
	if limit <= 0 || limit > longestSearch {
		limit = defaultSearch
	}
	if d, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(d))
	}
	end := time.Now().Add(limit - min(limit/20, 200*time.Millisecond))
	sctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()

	// The cameras that answer come first: one that is in the range too is looked at once.
	var list []*found
	if s.Search != searchRange {
		list, err = p.heard(sctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && s.Search == searchAnswer {
			return err
		}
	}
	sc := &scan{hosts: hosts, doors: s.doorways(p.usual), dial: p.dial}
	looks := looking{s: s, kept: p.kept, ctx: sctx, turns: make(chan struct{}, looksAtOnce), alone: s.Search == searchRange && len(hosts) == 1}
	if s.User == "" && s.Search == searchAnswer {
		looks.list = list
	} else {
		// The cameras of one address are looked at together, once its ports were asked.
		at := map[string][]*found{}
		for _, f := range list {
			at[f.host] = append(at[f.host], f)
		}
		inRange := map[string]bool{}
		for _, h := range hosts {
			inRange[h.addr.String()] = true
		}
		for h, list := range at {
			if !inRange[h] {
				looks.start(&host{}, list)
			}
		}
		if len(hosts) > 0 {
			// Time is kept to look at what is found last.
			ends, stop := context.WithDeadline(sctx, end.Add(-min(max(limit/5, 200*time.Millisecond), 3*time.Second)))
			sc.run(ends, func(h *host) {
				if heard := at[h.addr.String()]; len(heard)+len(h.answers) > 0 {
					looks.start(h, heard)
				}
			})
			stop()
		}
	}
	looks.all.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if list = looks.list; len(list) == 0 {
		switch asked := sc.asked.Load(); {
		case sc.finished < len(hosts):
			return cut(sc.finished, len(hosts))
		case asked > 0 && sc.nowhere.Load() == asked:
			return errors.New("the gateway has no way to this range: check the addresses, and the gateway's network settings")
		}
		return nil
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].order() < list[j].order() })
	for _, f := range list {
		if err := send(drv.Found(f.device(), drv.Words{}, f.via(sc.finished, len(hosts)))); err != nil {
			return err
		}
	}
	return nil
}

func cut(done, all int) error {
	d, a := strconv.Itoa(done), strconv.Itoa(all)
	return problem(problemCut, "", "the time was up before the whole range was asked ("+d+" of "+a+" addresses), and no camera was found so far: search a smaller range", "done", d, "all", a)
}

// hosts are the addresses a range search asks.
func (p *Protocol) hosts(s searching) ([]*host, error) {
	var list []netip.Addr
	spans, err := netprobe.ParseRanges(s.Range)
	switch {
	case err != nil:
		return nil, err
	case len(spans) > 0:
		list, err = addresses(spans)
	default:
		var own []netip.Prefix
		if own, err = p.own(); err == nil {
			list, err = around(own)
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]*host, len(list))
	for i, a := range list {
		out[i] = &host{addr: a}
	}
	return out, nil
}

// looking looks at the cameras found, some addresses at once.
type looking struct {
	s     searching
	kept  *signIns
	ctx   context.Context //nolint:containedctx // of one search
	alone bool
	turns chan struct{}
	all   sync.WaitGroup

	mu   sync.Mutex
	list []*found
}

// start looks at an address: the cameras heard from it, and what answered on its ports.
func (l *looking) start(h *host, heard []*found) {
	l.all.Go(func() {
		var list []*found
		select {
		case l.turns <- struct{}{}:
			list = l.look(h, heard)
			<-l.turns
		case <-l.ctx.Done():
			if list = heard; len(list) == 0 {
				list = []*found{h.camera()}
			}
			for _, f := range list {
				f.how = timeUp
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.list = append(l.list, list[:min(len(list), maxFound-len(l.list))]...)
	})
}

// camera is what answered at an address as one camera, by ONVIF where it has it.
func (h *host) camera() *found {
	d := h.byRank()[0]
	return &found{host: h.addr.String(), port: d.port, https: d.as == overHTTPS, rtsp: d.as == overRTSP, asked: true}
}

// look finds out how many cameras an address has and what each streams. Several ports are one camera, unless their ids
// or their serial numbers say otherwise (cameras behind one router). A sign-in refused by one of them is not sent to
// the next: where they cannot be told apart, it would be the same account refusing it twice.
func (l *looking) look(h *host, heard []*found) []*found {
	list := heard
	doubted := map[*found]bool{} // it may be one of those before it
	var streams []int
	for _, d := range h.byRank() {
		if d.as == overRTSP {
			streams = append(streams, d.port)
			continue
		}
		f := &found{host: h.addr.String(), port: d.port, https: d.as == overHTTPS, asked: true}
		if i := slices.IndexFunc(list, func(o *found) bool { return o.port == f.port }); i >= 0 {
			list[i].asked = true
			continue
		}
		list = append(list, f)
	}
	if len(list) == 0 {
		f := h.camera()
		by := &signer{user: l.s.User, password: l.s.Password, alone: l.alone, kept: l.kept, stop: told}
		if by.user == "" {
			by.stop = wantsUser
		}
		f.lookByRTSP(l.ctx, streams, by)
		return []*found{f}
	}
	if len(list) > 1 {
		list = l.apart(list, doubted)
	}
	var out []*found
	stopped := false
	for _, f := range list {
		if stopped && l.s.User != "" {
			if !doubted[f] {
				f.how = spared
				out = append(out, f)
			}
			continue
		}
		f.lookByONVIF(l.ctx, l.s.User, l.s.Password, l.kept)
		stopped = stopped || f.how == refusedUse || f.how == heldBack
		same := slices.IndexFunc(out, func(o *found) bool {
			return doubted[f] && (f.serial == "" || o.serial == "") || f.serial != "" && f.serial == o.serial && f.maker == o.maker && f.model == o.model
		})
		if same < 0 {
			out = append(out, f)
			continue
		}
		o := out[same]
		o.asked, o.heard, o.name = o.asked || f.asked, o.heard || f.heard, firstOf(o.name, f.name)
	}
	return out
}

// byRank are the ports that answered, the likelier first.
func (h *host) byRank() []doorway {
	out := slices.Clone(h.answers)
	slices.SortStableFunc(out, func(a, b doorway) int { return int(a.as) - int(b.as) })
	return out
}

// apart asks those of one address for their ids: the same id twice is one camera, and one without an id may be any.
func (l *looking) apart(list []*found, doubted map[*found]bool) []*found {
	var out []*found
	for _, f := range list {
		if !f.heard {
			ctx, cancel := context.WithTimeout(l.ctx, askWait)
			scheme := "http"
			if f.https {
				scheme = "https"
			}
			f.id = deviceID(ctx, scheme+"://"+net.JoinHostPort(f.host, strconv.Itoa(f.port))+devicePath)
			cancel()
		}
		if i := slices.IndexFunc(out, func(o *found) bool { return f.id != "" && o.id == f.id }); i >= 0 {
			out[i].asked, out[i].heard = out[i].asked || f.asked, out[i].heard || f.heard
			continue
		}
		doubted[f] = len(out) > 0 && (f.id == "" || slices.ContainsFunc(out, func(o *found) bool { return o.id == "" }))
		out = append(out, f)
	}
	return out
}

// heard are the cameras that answer a search, each once, however many networks and questions it answered on.
func (p *Protocol) heard(ctx context.Context) ([]*found, error) {
	pctx, cancel := context.WithTimeout(ctx, searchWindow(ctx))
	defer cancel()
	var mu sync.Mutex
	byID := map[string]found{}
	// Asked by both of ONVIF's types: older cameras answer to the first only.
	questions := [][]byte{question("dn", nsNetwork, "NetworkVideoTransmitter"), question("tds", nsDevice, "Device")}
	err := p.probe(pctx, questions, func(r reply) {
		for _, f := range matches(r) {
			mu.Lock()
			id := firstOf(f.id, f.host)
			if old, ok := byID[id]; ok {
				byID[id] = old.with(f)
			} else if len(byID) < maxFound {
				byID[id] = f
			}
			mu.Unlock()
		}
	})
	if err != nil {
		return nil, err
	}
	list := make([]*found, 0, len(byID))
	for _, f := range byID {
		f.heard = true
		list = append(list, &f)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].order() < list[j].order() })
	// A camera that takes a new id for each answer is still one address.
	at := map[string]bool{}
	return slices.DeleteFunc(list, func(f *found) bool {
		key := net.JoinHostPort(f.host, strconv.Itoa(f.port))
		defer func() { at[key] = true }()
		return at[key]
	}), nil
}

// order sorts by address, numbers as numbers.
func (f *found) order() string {
	if a, err := netip.ParseAddr(f.host); err == nil {
		b := a.As16()
		return "0" + string(b[:]) + strconv.Itoa(f.port)
	}
	return "1" + f.host
}

// with fills in what another answer of the same camera says more.
func (f found) with(o found) found {
	f.name, f.maker, f.model = firstOf(f.name, o.name), firstOf(f.maker, o.maker), firstOf(f.model, o.model)
	return f
}

// matches are the cameras of one datagram; none where it is something else.
func matches(r reply) []found {
	root, err := parse(r.raw)
	if err != nil || root.name != "Envelope" {
		return nil
	}
	var out []found
	for _, m := range root.at("Body", "ProbeMatches").all("ProbeMatch") {
		if len(out) >= 16 {
			break
		}
		f := found{id: plainID(m.str("EndpointReference", "Address"))}
		onvif, camera, other := false, strings.Contains(m.str("Types"), "NetworkVideoTransmitter"), false
		for _, s := range strings.Fields(m.str("Scopes")) {
			path, ok := strings.CutPrefix(s, scopePrefix)
			if !ok {
				continue
			}
			onvif = true
			key, value, _ := strings.Cut(path, "/")
			if v, err := url.PathUnescape(value); err == nil {
				value = v
			}
			value = tidy(value)
			switch strings.ToLower(key) {
			case "name":
				f.name = firstOf(f.name, value)
			case "hardware":
				f.model = firstOf(f.model, value)
			case "mfr", "manufacturer":
				f.maker = firstOf(f.maker, value)
			case "type":
				camera = camera || strings.HasPrefix(strings.ToLower(value), "video")
			case "profile":
				switch strings.ToLower(value) {
				case "streaming", "t", "m":
					camera = true
				default:
					other = true // access control, recorders
				}
			}
		}
		if !camera && (!onvif || other) || !f.reach(m.str("XAddrs"), r.from) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// reach takes the address a camera is reached at from those it gives: the one it answered from, as a camera with
// several networks, or one set up for another, also gives addresses that lead nowhere.
func (f *found) reach(addresses string, from netip.Addr) bool {
	var best *url.URL
	for _, a := range strings.Fields(addresses) {
		u, err := url.Parse(a)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		if u.Hostname() == from.String() && (best == nil || best.Hostname() != from.String()) || best == nil {
			best = u
		}
	}
	if best == nil || !from.IsValid() {
		return false
	}
	port, err := strconv.Atoi(portOf(best))
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	f.host, f.port, f.https, f.path = from.String(), port, best.Scheme == "https", best.Path
	return true
}

// device is a found camera as the connection settings that reach it. The password is never in them; the user is where
// the camera took the sign-in, which says that the password searched with is the right one.
func (f *found) device() *pb.DiscoveredDevice {
	cfg := map[string]any{"host": f.host, "port": f.port}
	address := net.JoinHostPort(f.host, strconv.Itoa(f.port))
	if f.rtsp {
		cfg = map[string]any{"mode": modeRTSP, "mainUrl": "rtsp://" + address + "/"}
		switch {
		case len(f.streams) > 0:
			cfg["mainUrl"] = f.streams[0].url
			if f.pair {
				cfg["smallUrl"] = f.streams[1].url
			}
		case len(f.asks) > 0:
			cfg["mainUrl"] = "rtsp://" + address + f.asks[0]
		}
	}
	if f.https {
		cfg["https"] = true
	}
	if f.path != "" && f.path != "/" && f.path != devicePath {
		cfg["path"] = f.path
	}
	if f.user != "" {
		cfg["user"] = f.user
	}
	js, _ := json.Marshal(cfg)
	d := &pb.DiscoveredDevice{ConfigJson: string(js)}
	if name := firstOf(f.name, strings.TrimSpace(f.maker+" "+f.model)); name != "" {
		d.Name = name
	} else {
		drv.Named(d, drv.Say("Camera at {address}", "address", address))
	}
	return drv.Found(d, f.words(address), drv.Words{})
}

// words describe a found camera, by its streams where they are known.
func (f *found) words(address string) drv.Words {
	names := make([]string, len(f.streams))
	for i, s := range f.streams {
		names[i] = s.text()
	}
	streams, paths := strings.Join(names, "; "), strings.Join(f.asks, ", ")
	if f.rtsp {
		switch f.how {
		case told:
			return drv.Say("Camera without ONVIF at {address}: {streams}", "address", address, "streams", streams)
		case refusedUse:
			return drv.Say("Camera without ONVIF at {address}: it refused this user and password. They were sent once only, so that it does not lock the account", "address", address)
		case heldBack:
			return drv.Say("Camera without ONVIF at {address}: it refused this user and password a short while ago, and they were not sent again yet, so that it does not lock the account", "address", address)
		case readable:
			return drv.Say("Camera without ONVIF at {address}: it wants the password in readable form, which is sent to a camera searched for alone only. Search again with this address as the range", "address", address)
		case wantsUser:
			if paths != "" {
				return drv.Say("Camera without ONVIF at {address}: it has {paths} and asks for a sign-in. Search again with its user and password to see its streams", "address", address, "paths", paths)
			}
			return drv.Say("Camera without ONVIF at {address}: it asks for a sign-in before it tells its streams. Search again with its user and password", "address", address)
		case timeUp:
			return drv.Say("Camera without ONVIF at {address}: the time was up before its streams were found. Search again with this address as the range", "address", address)
		}
		if f.how == unread {
			return drv.Say("Camera without ONVIF at {address}: its streams could not be read", "address", address)
		}
		return drv.Say("Camera without ONVIF at {address}: no stream at the addresses cameras commonly use. The camera's manual gives its stream's address", "address", address)
	}
	switch f.how {
	case told:
		return drv.Say("ONVIF camera at {address}: {streams}", "address", address, "streams", streams)
	case refusedUse:
		return drv.Say("ONVIF camera at {address}: it refused this user and password. They were sent once only, so that it does not lock the account. Many cameras keep the accounts for ONVIF apart from those of their own page", "address", address)
	case heldBack:
		return drv.Say("ONVIF camera at {address}: it refused this user and password a short while ago, and they were not sent again yet, so that it does not lock the account", "address", address)
	case wantsUser:
		return drv.Say("ONVIF camera at {address}: it asks for a sign-in. Search again with its user and password to see its streams", "address", address)
	case timeUp:
		return drv.Say("ONVIF camera at {address}: the time was up before its streams were read. Search again with this address as the range", "address", address)
	case untrusted:
		return drv.Say("ONVIF camera over HTTPS at {address}: the gateway does not trust its certificate yet, so no sign-in was sent. Connect it with the camera's certificate in its settings to see its streams", "address", address)
	case spared:
		return drv.Say("ONVIF camera at {address}: another camera at this address refused this user and password, so they were not sent to this one. Connect it with its own user and password to see its streams", "address", address)
	case unread:
		return drv.Say("ONVIF camera at {address}: its streams could not be read", "address", address)
	}
	switch {
	case f.maker != "" && f.model != "":
		return drv.Say("{maker} {model} at {address}", "maker", f.maker, "model", f.model, "address", address)
	case f.model != "":
		return drv.Say("{model} at {address}", "model", f.model, "address", address)
	}
	return drv.Say("ONVIF camera at {address}", "address", address)
}

// via is how it was found, and that a range was not asked whole.
func (f *found) via(done, all int) drv.Words {
	if done < all {
		switch {
		case !f.asked:
			return drv.Say("multicast search; the range search was not finished: {done} of {all} addresses asked", "done", done, "all", all)
		case f.heard:
			return drv.Say("multicast and range search, not finished: {done} of {all} addresses asked", "done", done, "all", all)
		}
		return drv.Say("range search, not finished: {done} of {all} addresses asked", "done", done, "all", all)
	}
	switch {
	case !f.asked:
		return drv.Say("multicast search")
	case f.heard:
		return drv.Say("multicast and range search")
	}
	return drv.Say("range search")
}
