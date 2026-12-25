// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/ipv4"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// to is a prober that asks stand-ins on this machine, each on a port of its own.
func to(t *testing.T, ports ...netip.AddrPort) prober {
	return func(ctx context.Context, questions [][]byte, got func(reply)) error {
		done := make(chan error, len(ports))
		for _, p := range ports {
			s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return err
			}
			go func() { done <- exchange(ctx, []*net.UDPConn{s}, p, questions, got) }()
		}
		for range ports {
			if err := <-done; err != nil {
				return err
			}
		}
		return nil
	}
}

func answering(t *testing.T, f standin.Found) netip.AddrPort {
	t.Helper()
	s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	go func() { _ = standin.ServeDiscovery(s, f) }()
	return s.LocalAddr().(*net.UDPAddr).AddrPort()
}

func discover(t *testing.T, p *Protocol) []*pb.DiscoveredDevice {
	t.Helper()
	var out []*pb.DiscoveredDevice
	if err := p.Discover(short(t, 1500*time.Millisecond), &pb.DiscoverRequest{}, func(d *pb.DiscoveredDevice) error {
		out = append(out, d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDiscoveryAnswersEachCameraOnce(t *testing.T) {
	r := newRig(t, standin.Options{})
	one := standin.DefaultFound(r.cfg["port"].(int))
	// The same camera on a second network, naming an address nobody reaches first.
	again := one
	again.XAddrs = "http://169.254.7.7/onvif/device_service " + one.XAddrs
	older := standin.Found{ID: "urn:uuid:2", Types: "dn:NetworkVideoTransmitter", XAddrs: "https://10.0.0.9:8443/onvif/services", Scopes: "onvif://www.onvif.org/hardware/M%201%0A onvif://www.onvif.org/mfr/Maker http://else/where"}
	door := standin.Found{ID: "urn:uuid:3", Types: "tds:Device", XAddrs: "http://{host}:81/onvif/device_service", Scopes: "onvif://www.onvif.org/Profile/C"}
	printer := standin.Found{ID: "urn:uuid:4", Types: "x:Device", XAddrs: "http://{host}:82/print", Scopes: "http://printers/"}
	r.p.probe = to(t, answering(t, one), answering(t, again), answering(t, older), answering(t, door), answering(t, printer))
	list := discover(t, r.p)
	if len(list) != 2 {
		t.Fatalf("%d cameras: %v", len(list), list)
	}
	var mine, old *pb.DiscoveredDevice
	for _, d := range list {
		if d.GetName() == "Two Eyes camera" {
			mine = d
		} else {
			old = d
		}
	}
	if mine.GetDescription() != "Two Eyes at 127.0.0.1:"+strings.TrimPrefix(r.srv.URL, "http://127.0.0.1:") || mine.GetViaKey() != "multicast search" {
		t.Errorf("found %v", mine)
	}
	if old.GetName() != "Maker M 1" || old.GetConfigJson() != `{"host":"127.0.0.1","https":true,"path":"/onvif/services","port":8443}` {
		t.Errorf("found %v", old)
	}
	// The settings found, and a sign-in, reach the camera.
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(mine.GetConfigJson()), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["user"], cfg["password"] = testUser, testPassword
	js, _ := json.Marshal(cfg)
	c, err := r.p.Dial(t.Context(), string(js))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

func TestDiscoveryBearsAnything(t *testing.T) {
	for _, raw := range []string{"", "x", "<a/>", "<Envelope/>", "<Envelope><Body><ProbeMatches><ProbeMatch/></ProbeMatches></Body></Envelope>",
		"<Envelope><Body><ProbeMatches><ProbeMatch><Types>dn:NetworkVideoTransmitter</Types><XAddrs>ftp://x http://[::1 http://h:99999/</XAddrs></ProbeMatch></ProbeMatches></Body></Envelope>",
		strings.Repeat("<a>", 1000)} {
		if f := matches(reply{from: netip.MustParseAddr("10.0.0.1"), raw: []byte(raw)}); len(f) != 0 {
			t.Errorf("%q: %v", raw, f)
		}
	}
}

// The search over real multicast, on this machine's loopback where it carries multicast.
func TestDiscoveryByMulticastOnLoopback(t *testing.T) {
	var lo *net.Interface
	ifs, _ := net.Interfaces()
	for i := range ifs {
		if ifs[i].Flags&net.FlagLoopback != 0 {
			lo = &ifs[i]
		}
	}
	if lo == nil {
		t.Skip("no loopback")
	}
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 0}
	s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(0, 0, 0, 0)})
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = s.Close() }()
	if err := ipv4.NewPacketConn(s).JoinGroup(lo, group); err != nil {
		t.Skipf("the loopback joins no group: %v", err)
	}
	go func() { _ = standin.ServeDiscovery(s, standin.DefaultFound(80)) }()
	port := uint16(s.LocalAddr().(*net.UDPAddr).Port)
	p := New()
	p.probe = func(ctx context.Context, questions [][]byte, got func(reply)) error {
		q, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return err
		}
		pc := ipv4.NewPacketConn(q)
		_ = pc.SetMulticastInterface(lo)
		_ = pc.SetMulticastLoopback(true)
		return exchange(ctx, []*net.UDPConn{q}, netip.AddrPortFrom(discoveryGroup.Addr(), port), questions, got)
	}
	if list := discover(t, p); len(list) != 1 || list[0].GetConfigJson() != `{"host":"127.0.0.1","port":80}` {
		t.Errorf("found %v", list)
	}
}
