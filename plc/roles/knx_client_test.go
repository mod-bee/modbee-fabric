// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	knx "github.com/otfabric/go-knx"
	"github.com/otfabric/go-knx/apdu"
	"github.com/otfabric/go-knx/dpt"
	"github.com/otfabric/go-knx/server"

	"github.com/mod-bee/modbee-fabric/plc"
)

// knxFarEnd is go-knx's KNXnet/IP server on loopback as the KNX interface: it records the group writes it takes from
// the tunnel, refuses those to the group addresses in refuse (a negative L_Data.con), and holds those to the ones in
// hold until the server closes (a write out when the tunnel drops).
type knxFarEnd struct {
	t      *testing.T
	s      *server.Server
	mu     sync.Mutex
	writes []string // "1/2/4=21.5"
	refuse map[string]bool
	hold   map[string]bool
	held   chan string
}

func startKNXFarEnd(t *testing.T, listen string, refuse, hold map[string]bool) *knxFarEnd {
	t.Helper()
	f := &knxFarEnd{t: t, refuse: refuse, hold: hold, held: make(chan string, 4)}
	temp, _ := dpt.Lookup("9.001")
	s, err := server.New(server.WithListenAddr(listen), server.WithDiscovery(false), server.WithTCP(false),
		server.WithIndividualAddress(knx.MustParseIndividualAddress("1.1.0")),
		server.WithTunnelAddresses(knx.MustParseIndividualAddress("1.1.10")),
		server.WithTelegramAuthorizer(func(ctx context.Context, req server.TelegramRequest) error {
			g, ok := req.Frame.Group()
			if !ok {
				return nil
			}
			svc, gv, err := apdu.ParseGroupValue(req.Frame.TPDU)
			if err != nil || svc != apdu.GroupValueWriteService {
				return nil
			}
			ga := g.String()
			if f.refuse[ga] {
				return errors.New("refused")
			}
			if f.hold[ga] {
				f.held <- ga
				<-ctx.Done()
				return ctx.Err()
			}
			v, _ := temp.Decode(gv.Data)
			f.mu.Lock()
			f.writes = append(f.writes, fmt.Sprintf("%s=%v", ga, v))
			f.mu.Unlock()
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.s = s
	t.Cleanup(func() { _ = s.Close() })
	return f
}

func (f *knxFarEnd) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

// clientEnv is the program for a client role: its values by variable, set by the test or by the role.
type clientEnv struct{ knxEnv }

func (e *clientEnv) set(v int, x any) {
	e.mu.Lock()
	e.values[v] = x
	e.mu.Unlock()
}

func (e *clientEnv) Write(v int, value any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.wrote[v] = value
	e.values[v] = value
	return nil
}

func clientRow(v int, name, address, access string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":"LREAL","addr":0},"address":%q,"access":%q}`, v, name, address, access))
}

func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *client) state(id string) (pb string, errs uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.devices[id]
	return d.state.String(), d.writeErrors
}

// KNX: after the tunnel comes back, a read-and-write point whose last write was refused, or was out when the tunnel
// dropped, is written again with the program's present value; one whose last write was confirmed is not.
func TestKNXClientWritesTheUnconfirmedAgainAfterAReconnect(t *testing.T) {
	far := startKNXFarEnd(t, "127.0.0.1:0", map[string]bool{"1/2/4": true}, map[string]bool{"1/2/5": true})
	listen := far.s.Addr().String()
	env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	c := newClient(env, "knx")
	t.Cleanup(c.Close)
	dev := &plc.Node{ID: "kd", Name: "Interface", Kind: "device", Type: "generic",
		Settings: json.RawMessage(fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"heartbeatSeconds":1,"readAtStart":false}`, far.s.Addr().Port())),
		Lists: map[string][]json.RawMessage{"points": {
			clientRow(1, "Refused", "1/2/4:DPT_Value_Temp", "readwrite"),
			clientRow(2, "Lost", "1/2/5:DPT_Value_Temp", "readwrite"),
			clientRow(3, "Taken", "1/2/6:DPT_Value_Temp", "readwrite"),
		}}}
	node := &plc.Node{ID: "k", Name: "KNX", Kind: "protocol", Type: "knx-client", Children: []*plc.Node{dev}}
	if err := c.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", 10*time.Second, func() bool { s, _ := c.state("kd"); return s == "UP" })
	// The program's start values (not written: a read-and-write point's first value is the device's to keep).
	c.Changed([]plc.Value{{Var: 1, Value: 20.0}, {Var: 2, Value: 30.0}, {Var: 3, Value: 40.0}})
	env.set(1, 20.0)
	env.set(2, 30.0)
	env.set(3, 40.0)
	// Taken: confirmed. Refused: a negative L_Data.con.
	env.set(3, 41.0)
	c.Changed([]plc.Value{{Var: 3, Value: 41.0}})
	waitFor(t, "41 taken", 5*time.Second, func() bool { return fmt.Sprint(far.taken()) == "[1/2/6=41]" })
	env.set(1, 21.0)
	c.Changed([]plc.Value{{Var: 1, Value: 21.0}})
	waitFor(t, "the refusal", 5*time.Second, func() bool { _, e := c.state("kd"); return e == 1 })
	// Lost: out when the interface goes away.
	env.set(2, 31.0)
	c.Changed([]plc.Value{{Var: 2, Value: 31.0}})
	select {
	case <-far.held:
	case <-time.After(5 * time.Second):
		t.Fatal("the write of 1/2/5 did not come")
	}
	// The program moves on meanwhile: its present value is what goes again.
	env.set(1, 22.0)
	_ = far.s.Close()
	waitFor(t, "the tunnel's end", 10*time.Second, func() bool { s, _ := c.state("kd"); return s != "UP" })
	again := startKNXFarEnd(t, listen, nil, nil)
	waitFor(t, "connected again", 20*time.Second, func() bool { s, _ := c.state("kd"); return s == "UP" })
	waitFor(t, "the unconfirmed written again", 5*time.Second, func() bool { return len(again.taken()) >= 2 })
	time.Sleep(500 * time.Millisecond)
	got := map[string]bool{}
	for _, w := range again.taken() {
		got[w] = true
	}
	if len(got) != 2 || !got["1/2/4=22"] || !got["1/2/5=31"] {
		t.Fatalf("written after the reconnect %v, want 1/2/4=22 and 1/2/5=31 (and not 1/2/6, confirmed)", again.taken())
	}
}
