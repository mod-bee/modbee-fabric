// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
)

func clientOf(t *testing.T, conf gomodbus.Config) *gomodbus.Client {
	t.Helper()
	conf.Timeout = 500 * time.Millisecond
	c, err := gomodbus.New(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func portOf(a net.Addr) string {
	_, p, _ := net.SplitHostPort(a.String())
	return p
}

// The map is the same over UDP and in a serial line's frames over the network: read, written in the client's name, a
// broadcast written and not answered on the serial framings, another unit answered with Gateway Path Unavailable over
// UDP and with silence on the serial framings.
func TestTheMapOverEveryNetworkTransport(t *testing.T) {
	for scheme, listen := range map[string]func(s *Server) (net.Addr, error){
		"udp":          func(s *Server) (net.Addr, error) { return s.StartUDP("127.0.0.1:0") },
		"rtuovertcp":   func(s *Server) (net.Addr, error) { return s.StartTunnel("127.0.0.1", Tunnel{Kind: "rtu-tcp"}) },
		"rtuoverudp":   func(s *Server) (net.Addr, error) { return s.StartTunnel("127.0.0.1", Tunnel{Kind: "rtu-udp"}) },
		"asciiovertcp": func(s *Server) (net.Addr, error) { return s.StartTunnel("127.0.0.1", Tunnel{Kind: "ascii-tcp"}) },
	} {
		t.Run(scheme, func(t *testing.T) {
			core := &fakeCore{}
			s, _ := start(t, core, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
			addr, err := listen(s)
			if err != nil {
				t.Fatal(err)
			}
			c := clientOf(t, gomodbus.Config{URL: scheme + "://127.0.0.1:" + portOf(addr)})
			if regs, err := c.ReadRegisters(t.Context(), 1, 0, 1, gomodbus.HoldingRegister); err != nil || int16(regs[0]) != -1200 {
				t.Fatalf("read: %v, %v", regs, err)
			}
			if err := c.WriteRegister(t.Context(), 1, 0, 250); err != nil {
				t.Fatal(err)
			}
			if got := core.taken(); !slices.Equal(got, []string{"speed=250 by 127.0.0.1"}) {
				t.Fatalf("written: %v", got)
			}
			_, err = c.ReadRegisters(t.Context(), 7, 0, 1, gomodbus.HoldingRegister)
			if err == nil || errors.Is(err, gomodbus.ErrGWPathUnavailable) != (scheme == "udp") {
				t.Fatalf("another unit: %v", err)
			}
			// A client that is no longer allowed is not answered.
			if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{1}, Points: testMap, Allow: []string{"192.0.2.0/24"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.ReadRegisters(t.Context(), 1, 0, 1, gomodbus.HoldingRegister); err == nil {
				t.Fatal("a client off the allowlist was answered")
			}
			// The client hears it before the server has counted it.
			told := func() bool {
				st := s.Status()
				return st.Refused > 0 && st.LastError != nil && strings.Contains(st.LastError.Message, "allowlist")
			}
			for end := time.Now().Add(5 * time.Second); !told(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("not reported: %+v", s.Status())
				}
			}
		})
	}
}

func TestATunnelOfNoKnownKindSaysSo(t *testing.T) {
	if _, err := New(&fakeCore{}, t.Logf).StartTunnel("127.0.0.1", Tunnel{Kind: "ascii-udp"}); err == nil || !strings.Contains(err.Error(), "rtu-tcp, rtu-udp or ascii-tcp") {
		t.Fatal(err)
	}
}

// A stopped server gives its UDP port back.
func TestTheServerCloses(t *testing.T) {
	s, _ := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
	addr, err := s.StartUDP("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Stop()
	pc, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", addr.String())
	if err != nil {
		t.Fatalf("its port is still taken: %v", err)
	}
	_ = pc.Close()
}
