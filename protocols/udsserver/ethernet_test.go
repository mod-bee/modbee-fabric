// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package udsserver

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/doip"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func onNetwork(t *testing.T, change func(*Config)) (*Server, *core, int) {
	t.Helper()
	cfg := config(points...)
	cfg.Link, cfg.Unit = canlink.Link{Transport: "ethernet"}, "1001"
	cfg.Ethernet = Ethernet{Port: freePort(t), Testers: 2, VIN: "WVWZZZ1JZ3W386752"}
	if change != nil {
		change(&cfg)
	}
	c := &core{}
	s := New(c, t.TempDir(), t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, c, cfg.Ethernet.Port
}

func joined(t *testing.T, e doip.Endpoint) (*doip.Client, error) {
	t.Helper()
	e.Host = "127.0.0.1"
	if err := e.Check(); err != nil {
		t.Fatal(err)
	}
	c, err := doip.Dial(t.Context(), e)
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

func asks(t *testing.T, l *doip.Link, q string) string {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(q, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := l.Send(ctx, b); err != nil {
		t.Fatal(err)
	}
	a, err := l.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ToUpper(hex.EncodeToString(a))
}

func TestTestersOverEthernet(t *testing.T) {
	s, c, port := onNetwork(t, func(c *Config) { c.SecurityKey = "01020304" })
	s.SetValues([]northbound.Value{q("level", 1000.0), q("temp", -2.0), q("on", 1.0), q("set", 5.0), q("rpm", 1726.0)})
	one, err := joined(t, doip.Endpoint{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	two, err := joined(t, doip.Endpoint{Port: port, Tester: "0E81"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := one.Link(one.Entity()), two.Link(two.Entity())
	want := func(l *doip.Link, ask, answer string) {
		t.Helper()
		if got := asks(t, l, ask); got != strings.ReplaceAll(answer, " ", "") {
			t.Errorf("%s: %s, not %s", ask, got, answer)
		}
	}
	want(a, "220200", "62 0200 03E8 FFFE 04")
	want(b, "010C", "410C1AF8")
	// Each tester has a session, and a key, of its own.
	want(a, "1003", "5003003201F4")
	want(a, "22F186", "62F18603")
	want(b, "22F186", "62F18601")
	seed, _ := hex.DecodeString(strings.TrimPrefix(asks(t, a, "2701"), "6701"))
	want(a, fmt.Sprintf("2702%02X%02X%02X%02X", seed[0]^1, seed[1]^2, seed[2]^3, seed[3]^4), "6702")
	want(b, "2E030007", "7F2E33")
	want(a, "2E030007", "6E0300")
	c.mu.Lock()
	if len(c.writes) != 1 || c.writes[0] != "set=7 from tester 127.0.0.1 (0E80) on 1001" {
		t.Errorf("written: %v", c.writes)
	}
	c.mu.Unlock()
	st := s.Status()
	if st.Unit != "1001" || !st.BusUp || len(st.Clients) != 2 || st.Bus != fmt.Sprintf("TCP port %d", port) {
		t.Errorf("%+v", st)
	}
	// All are asked at once: who has nothing to say is quiet.
	all := one.Link(doip.Everybody)
	defer all.Close()
	ctx, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer stop()
	_ = all.Send(ctx, []byte{0x22, 0x99, 0x99})
	if got, err := all.Receive(ctx); err == nil {
		t.Errorf("answered % X", got)
	}
}

// A tester that connects again has no more tries than one that stays.
func TestWrongKeysCountAcrossConnections(t *testing.T) {
	_, _, port := onNetwork(t, func(c *Config) { c.SecurityKey = "01020304" })
	var last string
	for i := range 4 {
		one, err := joined(t, doip.Endpoint{Port: port, Tester: fmt.Sprintf("0E9%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		l := one.Link(one.Entity())
		asks(t, l, "1003")
		if last = asks(t, l, "2701"); strings.HasPrefix(last, "67") {
			last = asks(t, l, "270200000000")
		}
		_ = one.Close()
	}
	if last != "7F2737" {
		t.Errorf("the fourth try: %s", last)
	}
}

func TestAMovedAndAnEncryptedPort(t *testing.T) {
	s, _, port := onNetwork(t, nil)
	s.SetValues([]northbound.Value{q("rpm", 1726.0)})
	first, err := joined(t, doip.Endpoint{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config(points...)
	cfg.Link, cfg.Unit, cfg.Version = canlink.Link{Transport: "ethernet"}, "1002", 2
	cfg.Ethernet = Ethernet{Port: freePort(t), Testers: 1, Encrypted: true}
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the tester is still connected to the port that moved")
	}
	ca, err := os.ReadFile(filepath.Join(s.pki, "own", "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	c, err := joined(t, doip.Endpoint{Port: cfg.Ethernet.Port, TLS: true, CaPem: string(ca), ServerName: host})
	if err != nil {
		t.Fatal(err)
	}
	if got := asks(t, c.Link(0x1002), "010C"); got != "410C1AF8" {
		t.Error(got)
	}
	if !s.Up() {
		t.Error("it is not up")
	}
	s.Stop()
	if s.Up() || s.Status().BusUp {
		t.Error("it is still up")
	}
}

func TestWhoMayAsk(t *testing.T) {
	s, _, port := onNetwork(t, func(c *Config) { c.Ethernet.Allow = []string{"10.0.0.0/8"} })
	if _, err := joined(t, doip.Endpoint{Port: port}); err == nil {
		t.Error("a tester that is not allowed was let in")
	}
	if st := s.Status(); st.Refused == 0 || st.LastError == nil {
		t.Errorf("%+v", st)
	}
}

func TestEthernetSettingsAreChecked(t *testing.T) {
	for say, change := range map[string]func(*Config){
		"17 characters":            func(c *Config) { c.Ethernet.VIN = "ABC" },
		"1 to 65535":               func(c *Config) { c.Ethernet.Port = -1 },
		"1 to 255 testers":         func(c *Config) { c.Ethernet.Testers = 0 },
		"not an address":           func(c *Config) { c.Ethernet.Allow = []string{"x"} },
		"is not a logical address": func(c *Config) { c.Unit = "7E3" },
		"are testers'":             func(c *Config) { c.Unit = "0E80" },
		"on a CAN bus":             func(c *Config) { c.Link = canlink.Link{Interface: "can0"} },
	} {
		cfg := config()
		cfg.Link, cfg.Unit, cfg.Ethernet = canlink.Link{Transport: "ethernet"}, "1001", Ethernet{Port: 13400, Testers: 4}
		change(&cfg)
		if err := New(nil, "", t.Logf).SetConfig(cfg); err == nil || !strings.Contains(err.Error(), say) {
			t.Errorf("%s: %v", say, err)
		}
	}
}

func TestTheUsualPorts(t *testing.T) {
	for encrypted, want := range map[bool]int{false: 13400, true: 3496} {
		cfg := config()
		cfg.Link, cfg.Unit, cfg.Ethernet = canlink.Link{Transport: "ethernet"}, "1001", Ethernet{Testers: 1, Encrypted: encrypted}
		if c, err := cfg.compile(); err != nil || c.cfg.Ethernet.Port != want {
			t.Errorf("encrypted %v: %+v, %v", encrypted, c, err)
		}
	}
}

func TestAnAnswerThatWouldBeTooLongIsNotMade(t *testing.T) {
	s, _, port := onNetwork(t, nil)
	s.SetValues([]northbound.Value{q("name", "WVWZZZ1JZ3W386752")})
	c, err := joined(t, doip.Endpoint{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	l := c.Link(0x1001)
	if got := asks(t, l, "22"+strings.Repeat("F190", 2000)); got != "7F2214" {
		t.Errorf("%.40s", got)
	}
	if err := l.Send(t.Context(), make([]byte, 5000)); err == nil || !strings.Contains(err.Error(), "longer than the vehicle takes") {
		t.Errorf("a question that is too long: %v", err)
	}
	if got := asks(t, l, "22F190"); got != "62F19057565A5A5A314A5A335733383637"+"3532" && len(got) != 6+34 {
		t.Errorf("after it: %s", got)
	}
}

func TestANewKeyShutsOutWhoHadTheOldOne(t *testing.T) {
	s, _, port := onNetwork(t, func(c *Config) { c.SecurityKey = "01020304" })
	s.SetValues([]northbound.Value{q("set", 5.0)})
	c, err := joined(t, doip.Endpoint{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	l := c.Link(0x1001)
	asks(t, l, "1003")
	seed, _ := hex.DecodeString(strings.TrimPrefix(asks(t, l, "2701"), "6701"))
	if got := asks(t, l, fmt.Sprintf("2702%02X%02X%02X%02X", seed[0]^1, seed[1]^2, seed[2]^3, seed[3]^4)); got != "6702" {
		t.Fatal(got)
	}
	cfg := s.cfg.cfg
	cfg.SecurityKey, cfg.Version = "0A0B", 2
	asks(t, l, "1003") // locked again
	asks(t, l, "2701") // a seed for the old key
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for ask, want := range map[string]string{"270201020304": "7F2724", "2E030007": "7F2E33"} {
		if got := asks(t, l, ask); got != want {
			t.Errorf("%s: %s, not %s", ask, got, want)
		}
	}
	seed, _ = hex.DecodeString(strings.TrimPrefix(asks(t, l, "2701"), "6701"))
	if got := asks(t, l, fmt.Sprintf("2702%02X%02X", seed[0]^0xA, seed[1]^0xB)); got != "6702" {
		t.Fatal(got)
	}
	cfg.SecurityKey, cfg.Version = "0C0D", 3
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := asks(t, l, "2E030007"); got != "7F2E33" {
		t.Errorf("let in with the old key: %s", got)
	}
}
