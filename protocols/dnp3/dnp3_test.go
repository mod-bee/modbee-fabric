// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"fmt"
	"math"
	"net"
	"strings"
	"testing"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/link"
	"github.com/otfabric/go-dnp3/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// commands: an outstation that does what it is told — a latch sets the output's status, a setpoint is held.
type commands struct {
	server.NopHandler
	s *server.Server
}

func (c *commands) Select(context.Context, server.Command) app.CommandStatus {
	return app.StatusSuccess
}

func (c *commands) Operate(_ context.Context, cmd server.Command, _ server.OperateType) app.CommandStatus {
	switch v := cmd.Value.(type) {
	case app.CROB:
		_ = c.s.Database().UpdateBinaryOutput(cmd.Index, app.Binary{Value: v.Op == app.OpLatchOn, Flags: app.FlagOnline})
	case app.AnalogOutput:
		_ = c.s.Database().UpdateAnalogOutput(cmd.Index, app.Analog{Value: v.Value, Flags: app.FlagOnline})
	}
	return app.StatusSuccess
}

// outstationAt runs an outstation (link address 10, master 1) on a free local port: AI 0 = 11.05 kV, AI 1 off-line,
// BI 0 on, a double-bit open, counter 0 = 1234, BO 0 off, AO 0 = 2.5.
func outstationAt(t *testing.T) int {
	t.Helper()
	cmds := &commands{}
	out, err := server.New(server.WithAddress(link.Address(10)), server.WithMasters(link.Address(1)), server.WithHandler(cmds))
	if err != nil {
		t.Fatal(err)
	}
	cmds.s = out
	db := out.Database()
	class1 := server.PointConfig{Class: 1}
	single := server.PointConfig{Class: 1, StaticVariation: 5, EventVariation: 7} // single precision: 11.05 stays 11.05
	for _, err := range []error{
		db.AddAnalogInput(0, single, app.Analog{Value: 11.05, Flags: app.FlagOnline}),
		db.AddAnalogInput(1, single, app.Analog{Value: 0, Flags: app.FlagCommLost}),
		db.AddBinaryInput(0, class1, app.Binary{Value: true, Flags: app.FlagOnline}),
		db.AddBinaryInput(1, class1, app.Binary{Flags: app.FlagOnline}),
		db.AddDoubleBitInput(0, class1, app.DoubleBitBinary{Value: app.DoubleBitOff, Flags: app.FlagOnline}),
		db.AddCounter(0, class1, app.Counter{Value: 1234, Flags: app.FlagOnline}),
		db.AddBinaryOutput(0, class1, app.Binary{Value: false, Flags: app.FlagOnline}),
		db.AddAnalogOutput(0, server.PointConfig{Class: 1, StaticVariation: 3}, app.Analog{Value: 2.5, Flags: app.FlagOnline}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = out.Serve(l) }()
	t.Cleanup(func() { _ = out.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

func item(id uint32, a string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: a, WireType: w, BitIndex: -1}
}

func TestAnOutstationIsReadAndCommanded(t *testing.T) {
	port := outstationAt(t)
	ctx := context.Background()
	c, err := New().Dial(ctx, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000}`, port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if id, err := c.Identity(ctx); err != nil || !strings.Contains(id, "outstation 10") {
		t.Fatalf("identity %q %v", id, err)
	}
	vs, err := c.Read(ctx, []*pb.Item{
		item(1, "analog-input:0", pb.WireType_FLOAT64), item(2, "ai:1", pb.WireType_FLOAT64), item(3, "binary-input:0", pb.WireType_BOOL),
		item(4, "double-bit:0", pb.WireType_BOOL), item(5, "counter:0", pb.WireType_UINT32), item(6, "bo:0", pb.WireType_BOOL),
		item(7, "analog-output:0", pb.WireType_FLOAT32), item(8, "analog-input:9", pb.WireType_FLOAT64),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := func(i int) any { v, _ := drv.FromValue(vs[i]); return v }
	if f, _ := got(0).(float64); math.Abs(f-11.05) > 1e-5 || vs[0].GetQuality() != drv.QualityGood { // single precision on the wire
		t.Errorf("AI 0: %v quality %d", got(0), vs[0].GetQuality())
	}
	if vs[1].GetQuality() != drv.QualityBad {
		t.Errorf("AI 1 (comm lost) quality %d, want bad", vs[1].GetQuality())
	}
	if got(2) != true || got(3) != false || got(4) != uint64(1234) || got(5) != false || got(6) != 2.5 {
		t.Errorf("BI 0, DBI 0, CT 0, BO 0, AO 0: %v %v %v %v %v", got(2), got(3), got(4), got(5), got(6))
	}
	if vs[7].GetQuality() != drv.QualityBad {
		t.Errorf("a point the outstation does not have reads bad, quality %d", vs[7].GetQuality())
	}

	// Controls: each confirmed by the output's status before the write returns.
	st, err := c.Write(ctx, []*pb.WriteItem{
		{Item: item(6, "binary-output:0", pb.WireType_BOOL), Value: &pb.Value{V: &pb.Value_B{B: true}}},
		{Item: item(7, "analog-output:0", pb.WireType_FLOAT32), Value: &pb.Value{V: &pb.Value_D{D: 11.25}}},
		{Item: item(1, "analog-input:0", pb.WireType_FLOAT64), Value: &pb.Value{V: &pb.Value_D{D: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !st[0].GetOk() || !st[1].GetOk() || st[2].GetOk() || !strings.Contains(st[2].GetError(), "input") {
		t.Fatalf("writes: %v", st)
	}
	vs, _ = c.Read(ctx, []*pb.Item{item(6, "bo:0", pb.WireType_BOOL), item(7, "ao:0", pb.WireType_FLOAT32)})
	if got(0) != true || got(1) != 11.25 {
		t.Errorf("after the controls: BO 0 %v, AO 0 %v", got(0), got(1))
	}
}

// A wrong link address is silence on the wire: the connection says which addresses to check, instead of hanging.
func TestWrongLinkAddressesAreNamed(t *testing.T) {
	port := outstationAt(t)
	_, err := New().Dial(context.Background(), fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"outstationAddress":11,"timeoutMs":1500}`, port))
	if err == nil || !strings.Contains(err.Error(), "link address (11)") {
		t.Fatalf("dial with a wrong outstation address: %v", err)
	}
}

func TestAPointIsATypeAndAnIndex(t *testing.T) {
	for in, want := range map[string]string{
		"analog-input:0": "analog-input:0", " AI:12 ": "analog-input:12", "bo:3": "binary-output:3", "double-bit:65535": "double-bit:65535",
	} {
		w := pb.WireType_FLOAT64
		if strings.Contains(want, "binary") || strings.Contains(want, "double") {
			w = pb.WireType_BOOL
		}
		if got, err := (Protocol{}).Validate(item(1, in, w)); err != nil || got != want {
			t.Errorf("%q: %q %v (want %q)", in, got, err, want)
		}
	}
	for _, bad := range []string{"analog-input", "ai:65536", "relay:1", "ai-0"} {
		if _, err := (Protocol{}).Validate(item(1, bad, pb.WireType_FLOAT64)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := (Protocol{}).Validate(item(1, "binary-input:0", pb.WireType_FLOAT64)); err == nil {
		t.Error("a binary input read as float64 was accepted")
	}
}
