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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"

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
}

// Discover asks the gateway's networks for ONVIF cameras and answers each as the settings that reach it, once, however
// many networks and questions it answered on.
func (p *Protocol) Discover(ctx context.Context, _ *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	pctx, cancel := context.WithTimeout(ctx, searchWindow(ctx))
	defer cancel()
	var mu sync.Mutex
	byID := map[string]found{}
	// Asked by both of ONVIF's types: older cameras answer to the first only.
	questions := [][]byte{question("dn", nsNetwork, "NetworkVideoTransmitter"), question("tds", nsDevice, "Device")}
	err := p.probe(pctx, questions, func(r reply) {
		for _, f := range matches(r) {
			mu.Lock()
			if old, ok := byID[f.id]; ok {
				byID[f.id] = old.with(f)
			} else if len(byID) < maxFound {
				byID[f.id] = f
			}
			mu.Unlock()
		}
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	list := make([]found, 0, len(byID))
	at := map[string]bool{}
	for _, f := range byID {
		list = append(list, f)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].order() < list[j].order() })
	for _, f := range list {
		// A camera that takes a new id for each answer is still one address.
		key := net.JoinHostPort(f.host, strconv.Itoa(f.port))
		if at[key] {
			continue
		}
		at[key] = true
		if err := send(f.device()); err != nil {
			return err
		}
	}
	return nil
}

// order sorts by address, numbers as numbers.
func (f found) order() string {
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
		f := found{id: m.str("EndpointReference", "Address")}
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
		if f.id == "" {
			f.id = f.host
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

// device is a found camera as the connection settings that reach it: the sign-in is all that is left to give.
func (f found) device() *pb.DiscoveredDevice {
	cfg := map[string]any{"host": f.host, "port": f.port}
	if f.https {
		cfg["https"] = true
	}
	if f.path != "" && f.path != "/" && f.path != devicePath {
		cfg["path"] = f.path
	}
	js, _ := json.Marshal(cfg)
	address := net.JoinHostPort(f.host, strconv.Itoa(f.port))
	d := &pb.DiscoveredDevice{ConfigJson: string(js)}
	name := firstOf(f.name, strings.TrimSpace(f.maker+" "+f.model))
	if name != "" {
		d.Name = name
	} else {
		drv.Named(d, drv.Say("Camera at {address}", "address", address))
	}
	desc := drv.Say("ONVIF camera at {address}", "address", address)
	switch {
	case f.maker != "" && f.model != "":
		desc = drv.Say("{maker} {model} at {address}", "maker", f.maker, "model", f.model, "address", address)
	case f.model != "":
		desc = drv.Say("{model} at {address}", "model", f.model, "address", address)
	}
	return drv.Found(d, desc, drv.Say("multicast search"))
}
