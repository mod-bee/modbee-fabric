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

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Each driver of the program says which of its points act when written (driver.Commander): a Trigger runs a
// function, a Control carries the command in its value, the rest set values the device keeps.
func TestTheDriversSayWhichPointsAreCommands(t *testing.T) {
	h := driver.NewHost("plc", "test", builtIn("")...)
	for _, c := range []struct {
		typ, address string
		wire         pb.WireType
		options      string
		want         driver.Command
	}{
		{"bacnet", "device,1001/@reinitialize", pb.WireType_STRING, "", driver.Control},
		{"bacnet", "analog-value,7/@exists", pb.WireType_BOOL, "", driver.Control},
		{"bacnet", "analog-value,1/present-value", pb.WireType_FLOAT32, "", driver.NotCommand},
		{"dnp3", "integrity-poll", pb.WireType_BOOL, "", driver.Trigger},
		{"dnp3", "binary-output:0", pb.WireType_BOOL, "", driver.Control},
		{"dnp3", "analog-output:2", pb.WireType_FLOAT64, "", driver.Control},
		{"dnp3", "analog-input:0", pb.WireType_FLOAT64, "", driver.NotCommand},
		{"iec-104", "47/interrogation", pb.WireType_BOOL, "", driver.Trigger},
		{"iec-104", "47/11", pb.WireType_BOOL, "", driver.Control},
		{"iec-104", "47/11", pb.WireType_FLOAT32, `{"command":"parameter-threshold"}`, driver.NotCommand},
		{"iec-101", "1/clock-sync", pb.WireType_BOOL, "", driver.Trigger},
		{"iec-103", "interrogation", pb.WireType_BOOL, "", driver.Trigger},
		{"iec-103", "160/16", pb.WireType_BOOL, "", driver.Control},
		{"iec-61850", "IEDLD1/CSWI1.Pos[CO]", pb.WireType_BOOL, "", driver.Control},
		{"iec-61850", "setting-group:IEDLD1/active", pb.WireType_UINT8, "", driver.Control},
		{"iec-61850", "IEDLD1/MMXU1.TotW.mag.f[MX]", pb.WireType_FLOAT32, "", driver.NotCommand},
		{"ethernet-ip", "@reset", pb.WireType_STRING, "", driver.Control},
		{"ethernet-ip", "Pump1_Speed", pb.WireType_FLOAT32, "", driver.NotCommand},
		{"profinet", "station/signal", pb.WireType_BOOL, "", driver.Trigger},
		{"profinet", "station/name", pb.WireType_STRING, "", driver.Control},
		{"profinet", "2.1/out/0", pb.WireType_UINT8, "", driver.NotCommand},
		{"canopen", "SYNC", pb.WireType_UINT32, "", driver.Trigger},
		{"canopen", "DRIVE:5:STATE", pb.WireType_STRING, "", driver.Control},
		{"canopen", "SDO:5:0x1018/1:UNSIGNED32", pb.WireType_UINT32, "", driver.NotCommand},
		{"knx", "1/2/3:DPT_Trigger", pb.WireType_BOOL, "", driver.Trigger},
		{"knx", "1/2/4:DPT_SceneNumber", pb.WireType_UINT8, "", driver.Control},
		{"knx", "1/2/5:DPT_Switch", pb.WireType_BOOL, "", driver.NotCommand},
		{"opc-ua", "ns=2;i=5", pb.WireType_JSON, `{"mode":"method","objectId":"ns=2;i=1"}`, driver.Control},
		{"opc-ua", "ns=2;i=5", pb.WireType_FLOAT64, "", driver.NotCommand},
		{"s7", "%DB1.DBW20", pb.WireType_INT16, "", driver.NotCommand},
		{"snmp", "1.3.6.1.2.1.1.6.0", pb.WireType_STRING, "", driver.NotCommand},
	} {
		chk := &pb.AddressCheck{Type: c.typ, Address: c.address, WireType: c.wire, Count: 1, BitIndex: -1, OptionsJson: c.options}
		res, err := h.ValidateAddress(t.Context(), chk)
		if err != nil || !res.GetOk() {
			t.Fatalf("%s %s as %s: %v %s", c.typ, c.address, c.wire, err, res.GetError())
		}
		it := &pb.Item{Address: c.address, WireType: c.wire, Count: 1, BitIndex: -1, OptionsJson: c.options}
		if got := h.CommandOf(c.typ, it); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.typ, c.address, got, c.want)
		}
	}
}

// cmdProto is a protocol whose "trigger" and "control" points are commands; its connections record the writes, and
// fail their next read (the host reconnects) or are refused (the device away) when told.
type cmdProto struct {
	mu            sync.Mutex
	writes        map[string][]any
	failRead, off bool
	dials         int
}

func (p *cmdProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "cmd"} }
func (p *cmdProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *cmdProto) Command(it *pb.Item) driver.Command {
	return map[string]driver.Command{"trigger": driver.Trigger, "control": driver.Control}[it.GetAddress()]
}
func (p *cmdProto) Dial(context.Context, string) (driver.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.off {
		return nil, errors.New("no answer from the device")
	}
	p.dials++
	return cmdConn{p: p}, nil
}

func (p *cmdProto) set(f func(p *cmdProto)) { p.mu.Lock(); f(p); p.mu.Unlock() }

func (p *cmdProto) wrote(address string) []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.writes[address]...)
}

type cmdConn struct {
	plainConn
	p *cmdProto
}

func (c cmdConn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	c.p.mu.Lock()
	fail := c.p.failRead
	c.p.failRead = false
	c.p.mu.Unlock()
	if fail {
		return nil, errors.New("the link dropped")
	}
	return c.plainConn.Read(ctx, items)
}

func (c cmdConn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	c.p.mu.Lock()
	for _, w := range items {
		v, _ := driver.FromValue(w.GetValue())
		c.p.writes[w.GetItem().GetAddress()] = append(c.p.writes[w.GetItem().GetAddress()], v)
	}
	c.p.mu.Unlock()
	return c.plainConn.Write(ctx, items)
}

// A command point acts only when the program changes it: not its start value, not again after a reconnect, not
// while the device is away (counted as a write error instead of acting later); a Trigger's BOOL when it turns TRUE,
// a Control's each value, empty text never. A point that sets a value is written its start value and again after a
// reconnect, as an output image.
func TestACommandActsOnlyWhenTheProgramChangesIt(t *testing.T) {
	p := &cmdProto{writes: map[string][]any{}}
	withDrivers(t, p)
	env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	c := newClient(env, "cmd")
	t.Cleanup(c.Close)
	row := func(v int, name, typ, address, access string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":%q,"length":16,"addr":0},"address":%q,"access":%q}`, v, name, typ, address, access))
	}
	dev := &plc.Node{ID: "d", Name: "Dev", Kind: "device", Type: "generic", Settings: json.RawMessage(`{"scanMs":50}`),
		Lists: map[string][]json.RawMessage{"points": {
			row(1, "Run", "BOOL", "trigger", "write"), row(2, "Reinit", "STRING", "control", "write"),
			row(3, "Speed", "LREAL", "value", "write"), row(4, "In", "LREAL", "in", "read"),
		}}}
	apply := func(dev *plc.Node) {
		t.Helper()
		if err := c.Apply(t.Context(), &plc.Node{ID: "n", Name: "Proto", Kind: "protocol", Type: "x", Settings: json.RawMessage(`{}`), Children: []*plc.Node{dev}}); err != nil {
			t.Fatal(err)
		}
	}
	apply(dev)
	up := func() bool { s, _ := c.state("d"); return s == "UP" }
	waitFor(t, "connected", 5*time.Second, up)
	count := func(address string, n int) {
		t.Helper()
		waitFor(t, fmt.Sprintf("%s written %d times", address, n), 2*time.Second, func() bool { return len(p.wrote(address)) >= n })
		time.Sleep(100 * time.Millisecond) // and no more
		if got := p.wrote(address); len(got) != n {
			t.Fatalf("%s written %v, want %d writes", address, got, n)
		}
	}
	change := func(v int, x any) {
		env.set(v, x)
		c.Changed([]plc.Value{{Var: v, Value: x}})
	}

	c.Changed([]plc.Value{{Var: 1, Value: true}, {Var: 2, Value: "warmstart"}, {Var: 3, Value: 5.0}}) // the start values
	env.set(1, true)
	env.set(2, "warmstart")
	env.set(3, 5.0)
	count("value", 1)
	count("trigger", 0)
	count("control", 0)

	change(1, false) // a Trigger turning FALSE does not act
	count("trigger", 0)
	change(1, true) // turning TRUE it does
	count("trigger", 1)
	change(2, "") // empty text is not a command
	count("control", 0)
	change(2, "coldstart")
	count("control", 1)

	p.set(func(p *cmdProto) { p.failRead = true }) // the link drops and comes back
	waitFor(t, "reconnected", 5*time.Second, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.dials >= 2 && up() })
	count("value", 2) // the output image again
	count("trigger", 1)
	count("control", 1)

	p.set(func(p *cmdProto) { p.failRead, p.off = true, true }) // away
	waitFor(t, "away", 5*time.Second, func() bool { return !up() })
	_, before := c.state("d")
	change(1, false)
	change(1, true)
	change(2, "warmstart")
	if _, after := c.state("d"); after != before+2 {
		t.Fatalf("commands while away: %d write errors, want %d", after, before+2)
	}
	p.set(func(p *cmdProto) { p.off = false })
	waitFor(t, "back", 5*time.Second, up)
	count("trigger", 1)
	count("control", 1)

	// an online change that keeps the variables: the runtime's copy of them is no change, so the program's value the
	// host has is the start value, and the program's next change of a command acts; the same device kept, then a new one
	apply(dev)
	change(2, "coldstart")
	count("control", 2)
	moved := *dev
	moved.ID = "d2"
	apply(&moved)
	waitFor(t, "the new device connected", 5*time.Second, func() bool { s, _ := c.state("d2"); return s == "UP" })
	change(2, "warmstart")
	count("control", 3)
	count("trigger", 1)
}
