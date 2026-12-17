// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/client"
	"github.com/otfabric/go-knx/secure"
	"github.com/otfabric/go-knx/tunnel"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

type write struct {
	tag    string
	value  any
	client string
}

type fakeWriter struct {
	mu     sync.Mutex
	writes []write
	refuse map[string]string
}

func (f *fakeWriter) Write(_ context.Context, tag string, v any, who string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, write{tag, v, who})
	if msg, ok := f.refuse[tag]; ok {
		return errors.New(msg)
	}
	return nil
}

func (f *fakeWriter) taken() []write {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

func points() []Point {
	return []Point{
		{TagID: "t1", Path: "Room/temp", DataType: "float", Address: "1/2/3:DPT_Value_Temp", Writable: true},
		{TagID: "t2", Path: "Room/light", DataType: "bool", Address: "1/2/4:DPT_Switch", Writable: true, Transmit: true},
		{TagID: "t3", Path: "Room/count", DataType: "int", Address: "1/2/5:DPT_Value_2_Ucount"},
		{TagID: "t4", Path: "Room/limit", DataType: "int", Address: "1/2/6:DPT_Scaling", Writable: true},
	}
}

func baseConfig() Config {
	return Config{Version: 1, Name: "test", Address: "1.1.250", TunnelAddresses: []string{"1.1.251", "1.1.252"}, TCP: true,
		Security: securityNone, Points: points()}
}

func start(t *testing.T, cfg Config) (*Server, *fakeWriter, string) {
	t.Helper()
	w := &fakeWriter{refuse: map[string]string{"t4": "Out of the tag's write range."}}
	s := New(w, t.Logf)
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	s.SetValues([]northbound.Value{{ID: "t1", V: 21.5, Q: 192}, {ID: "t2", V: true, Q: 192}, {ID: "t3", V: 7.0, Q: 192}, {ID: "t4", V: 40.0, Q: 192}})
	settle(t, s)
	return s, w, s.Addr().String()
}

// settle waits until the paced group writes are sent (pace.go), so a client that connects next does not get them.
func settle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.pace.waiting() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the paced group writes were not sent")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
}

func dial(t *testing.T, addr string, opts ...tunnel.Option) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := client.DialTunnel(ctx, addr, append([]tunnel.Option{tunnel.WithConfirm(true, 3*time.Second)}, opts...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func read(t *testing.T, c *client.Client, ga, dptID string) (any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, err := c.GroupRead(ctx, knx.MustParseGroupAddress(ga), client.WithDPT(dptID))
	if err != nil {
		return nil, err
	}
	return r.Decode(dptID)
}

func groupWrite(t *testing.T, c *client.Client, ga, dptID string, v any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	return c.GroupWrite(ctx, knx.MustParseGroupAddress(ga), v, client.WithDPT(dptID))
}

func TestServer_ReadsWritesAndRefusals(t *testing.T) {
	s, w, addr := start(t, baseConfig())
	c := dial(t, addr)
	if v, err := read(t, c, "1/2/3", "9.001"); err != nil || v != 21.5 {
		t.Fatalf("temperature %v %v", v, err)
	}
	if v, err := read(t, c, "1/2/5", "7.001"); err != nil || v != uint64(7) {
		t.Fatalf("count %v %T %v", v, v, err)
	}
	// A writable row: core gets the tag, the value and who wrote; the group object then answers it.
	if err := groupWrite(t, c, "1/2/3", "9.001", 19.5); err != nil {
		t.Fatal(err)
	}
	got := w.taken()
	if len(got) != 1 || got[0].tag != "t1" || got[0].value != 19.5 || !strings.HasPrefix(got[0].client, "127.0.0.1 (1.1.25") {
		t.Fatalf("writes %+v", got)
	}
	if v, err := read(t, c, "1/2/3", "9.001"); err != nil || v != 19.5 {
		t.Fatalf("after the write %v %v", v, err)
	}
	// A row that is not writable: refused, and core never sees it.
	if err := groupWrite(t, c, "1/2/5", "7.001", 9); err == nil {
		t.Fatal("a write to a read-only row was taken")
	}
	// A write core refuses: refused, and the group object keeps its value.
	if err := groupWrite(t, c, "1/2/6", "5.001", 90.0); err == nil {
		t.Fatal("a write core refused was taken")
	}
	if got := w.taken(); len(got) != 1 || got[0].tag != "t4" {
		t.Fatalf("writes %+v", got)
	}
	if v, err := read(t, c, "1/2/6", "5.001"); err != nil {
		t.Fatalf("limit %v %v", v, err)
	}
	// A value that is not good: its reads are refused; others still answer.
	s.SetValues([]northbound.Value{{ID: "t1", V: 19.5, Q: 522}})
	if _, err := read(t, c, "1/2/3", "9.001"); err == nil {
		t.Fatal("a value that is not good was answered")
	}
	if _, err := read(t, c, "1/2/5", "7.001"); err != nil {
		t.Fatal(err)
	}
	s.SetStale()
	if _, err := read(t, c, "1/2/5", "7.001"); err == nil {
		t.Fatal("a value was answered while core was silent")
	}
	if st := s.Status(); len(st.Clients) != 1 || st.Requests == 0 || st.Exceptions == 0 {
		t.Fatalf("status %+v", st)
	}
}

func TestServer_TransmitsChangesAndTakesANewMap(t *testing.T) {
	s, _, addr := start(t, baseConfig())
	c := dial(t, addr)
	sub := c.Subscribe(8, knx.MustParseGroupAddress("1/2/4"))
	s.SetValues([]northbound.Value{{ID: "t2", V: false, Q: 192}})
	select {
	case tg := <-sub.C():
		if v, err := tg.Decode("1.001"); err != nil || v != false {
			t.Fatalf("transmitted %+v", tg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the change was not sent")
	}
	// The same value again is not sent again.
	s.SetValues([]northbound.Value{{ID: "t2", V: false, Q: 192}})
	select {
	case tg := <-sub.C():
		t.Fatalf("an unchanged value was sent: %+v", tg)
	case <-time.After(300 * time.Millisecond):
	}
	// A new map: a row added and one dropped, on the same tunnel.
	cfg := baseConfig()
	cfg.Version = 2
	cfg.Points = append(cfg.Points[1:], Point{TagID: "t5", Path: "Room/name", DataType: "string", Address: "2/0/1:DPT_String_ASCII"})
	s.SetValues([]northbound.Value{{ID: "t5", V: "north", Q: 192}})
	if err := s.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if v, err := read(t, c, "2/0/1", "16.000"); err != nil || v != "north" {
		t.Fatalf("new row %v %v", v, err)
	}
	if _, err := read(t, c, "1/2/3", "9.001"); err == nil {
		t.Fatal("a dropped row still answers")
	}
	if s.Version() != 2 {
		t.Fatal("version")
	}
}

func TestServer_SecureTunnel(t *testing.T) {
	cfg := baseConfig()
	cfg.Security = securityPassword
	cfg.DeviceAuthentication = "device-pass"
	cfg.Users = []User{{ID: 2, Password: "user-pass", Address: "1.1.252"}}
	_, w, addr := start(t, cfg)
	creds, err := secure.NewCredentials(2, "user-pass", "device-pass")
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, addr, tunnel.WithTCP(), tunnel.WithSecure(creds))
	if v, err := read(t, c, "1/2/3", "9.001"); err != nil || v != 21.5 {
		t.Fatalf("secure read %v %v", v, err)
	}
	if err := groupWrite(t, c, "1/2/3", "9.001", 18.0); err != nil {
		t.Fatal(err)
	}
	if got := w.taken(); len(got) != 1 || !strings.HasSuffix(got[0].client, "(1.1.252)") {
		t.Fatalf("writes %+v", got)
	}
	// A plain tunnel is refused by a secure server.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if c2, err := client.DialTunnel(ctx, addr, []tunnel.Option{tunnel.WithTCP()}); err == nil {
		_ = c2.Close()
		t.Fatal("a plain tunnel was let in")
	}
}

func TestServer_AllowList(t *testing.T) {
	cfg := baseConfig()
	cfg.Allow = []string{"10.0.0.0/8"}
	_, _, addr := start(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if c, err := client.DialTunnel(ctx, addr, nil); err == nil {
		_ = c.Close()
		t.Fatal("a client outside the allowlist was let in")
	}
}

func TestConfig_Problems(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no tunnel":   func(c *Config) { c.TunnelAddresses = nil },
		"own address": func(c *Config) { c.TunnelAddresses = []string{"1.1.250"} },
		"bad address": func(c *Config) { c.Address = "1.1" },
		"duplicate group": func(c *Config) {
			c.Points = append(c.Points, Point{TagID: "x", Path: "x", DataType: "float", Address: "1/2/3:DPT_Value_Temp"})
		},
		"text as switch": func(c *Config) {
			c.Points = []Point{{TagID: "x", Path: "x", DataType: "string", Address: "1/2/3:DPT_Switch"}}
		},
		"json tag kind": func(c *Config) {
			c.Points = []Point{{TagID: "x", Path: "x", DataType: "array", Address: "1/2/3:DPT_Switch"}}
		},
		"device point": func(c *Config) {
			c.Points = []Point{{TagID: "x", Path: "x", DataType: "int", Address: "1.1.5:DESCRIPTOR"}}
		},
		"allow": func(c *Config) { c.Allow = []string{"nowhere"} },
		"secure no tcp": func(c *Config) {
			c.Security, c.DeviceAuthentication, c.Users, c.TCP = securityPassword, "d", []User{{ID: 2, Password: "u"}}, false
		},
		"user id": func(c *Config) {
			c.Security, c.DeviceAuthentication, c.Users = securityPassword, "d", []User{{ID: 200, Password: "u"}}
		},
		"backbone key": func(c *Config) { c.Security, c.BackboneKey = securityPassword, "abc" },
		"keyring":      func(c *Config) { c.Security, c.Keyring = securityKeyring, "<Keyring/>" },
		"security":     func(c *Config) { c.Security = "magic" },
	} {
		cfg := baseConfig()
		mutate(&cfg)
		if _, err := cfg.compile(); err == nil {
			t.Errorf("%s: no problem", name)
		}
	}
	cfg := baseConfig()
	cfg.Security, cfg.BackboneKey, cfg.Routing = securityPassword, strings.Repeat("ab", 16), true
	c, err := cfg.compile()
	if err != nil || c.backbone == nil || c.device != nil {
		t.Fatalf("routing key alone: %v %+v", err, c)
	}
}

func TestServer_ReadAndUpdateFlags(t *testing.T) {
	off := false
	cfg := baseConfig()
	cfg.Points = []Point{
		{TagID: "t1", Path: "Room/temp", DataType: "float", Address: "1/2/3:DPT_Value_Temp", Read: &off},
		{TagID: "t2", Path: "Room/setpoint", DataType: "float", Address: "1/2/7:DPT_Value_Temp", Update: true},
		{TagID: "t3", Path: "Room/count", DataType: "int", Address: "1/2/5:DPT_Value_2_Ucount"},
	}
	_, w, addr := start(t, cfg)
	c := dial(t, addr)
	// No R flag: the read is left unanswered.
	ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
	defer cancel()
	if r, err := c.GroupRead(ctx, knx.MustParseGroupAddress("1/2/3"), client.WithDPT("9.001")); err == nil {
		t.Fatalf("a row without the read flag answered %+v", r)
	}
	// The U flag: a response goes through core and the group object takes it.
	rctx, rcancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer rcancel()
	if err := c.GroupRespond(rctx, knx.MustParseGroupAddress("1/2/7"), 22.0, client.WithDPT("9.001")); err != nil {
		t.Fatal(err)
	}
	if err := c.GroupRespond(rctx, knx.MustParseGroupAddress("1/2/5"), 3, client.WithDPT("7.001")); err != nil {
		t.Fatal(err)
	}
	if got := w.taken(); len(got) != 1 || got[0].tag != "t2" || got[0].value != 22.0 {
		t.Fatalf("writes %+v", got)
	}
	if v, err := read(t, c, "1/2/7", "9.001"); err != nil || v != 22.0 {
		t.Fatalf("updated %v %v", v, err)
	}
	if v, err := read(t, c, "1/2/5", "7.001"); err != nil || v != uint64(7) {
		t.Fatalf("a row without the update flag took a response: %v %v", v, err)
	}
}
