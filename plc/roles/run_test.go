// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// runProto dials connections that follow the application's RUN and STOP (driver.Runner): each connection's state as
// it was dialled (driver.AppStopped) and as told since.
type runProto struct {
	mu    sync.Mutex
	conns []*runConn
}

func (p *runProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "run"} }
func (p *runProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *runProto) Dial(ctx context.Context, _ string) (driver.Conn, error) {
	c := &runConn{run: !driver.AppStopped(ctx)}
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
	return c, nil
}

// running: every connection dialled is in RUN (want true) or STOP.
func (p *runProto) running(t *testing.T, conns int, want bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		p.mu.Lock()
		ok := len(p.conns) == conns
		for _, c := range p.conns {
			ok = ok && c.running() == want
		}
		p.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("not %d connections in RUN %v", conns, want)
		}
	}
}

type runConn struct {
	plainConn
	mu  sync.Mutex
	run bool
}

func (c *runConn) SetRun(run bool) { c.mu.Lock(); c.run = run; c.mu.Unlock() }
func (c *runConn) running() bool   { c.mu.Lock(); defer c.mu.Unlock(); return c.run }

// The program's STOP reaches the devices' connections (a PROFINET controller's: substitute values), a device added
// while it stops is dialled so; with the node's substituteOnStop false they stay in RUN.
func TestTheDevicesFollowTheProgramsStop(t *testing.T) {
	p := &runProto{}
	withDrivers(t, p)
	env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	c := newClient(env, "run")
	defer c.Close()
	device := func(id string) *plc.Node {
		return &plc.Node{ID: id, Name: id, Kind: "device", Type: "generic", Settings: json.RawMessage(`{"scanMs":1000}`),
			Lists: map[string][]json.RawMessage{"points": {clientRow(1, "Out", "out", "write")}}}
	}
	node := func(settings string, devs ...*plc.Node) *plc.Node {
		return &plc.Node{ID: "n", Name: "PN", Kind: "protocol", Type: "x", Settings: json.RawMessage(settings), Children: devs}
	}
	a, b := device("a"), device("b")
	if err := c.Apply(t.Context(), node(`{}`, a)); err != nil {
		t.Fatal(err)
	}
	p.running(t, 1, true)
	c.Running(false)
	p.running(t, 1, false)
	if err := c.Apply(t.Context(), node(`{}`, a, b)); err != nil {
		t.Fatal(err)
	}
	p.running(t, 2, false) // b dialled in STOP
	c.Running(true)
	p.running(t, 2, true)
	if err := c.Apply(t.Context(), node(`{"substituteOnStop":false}`, a, b)); err != nil {
		t.Fatal(err)
	}
	c.Running(false)
	time.Sleep(20 * time.Millisecond)
	p.running(t, 2, true) // the outputs keep flowing
	if err := c.Apply(t.Context(), node(`{"substituteOnStop":true}`, a, b)); err != nil {
		t.Fatal(err)
	}
	p.running(t, 2, false) // the setting on again while the program stops
}
