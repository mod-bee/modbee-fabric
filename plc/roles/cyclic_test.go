// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// cycProto dials a connection of cyclic I/O (as PROFINET's and EtherNet/IP's implicit I/O are): it reports a value
// when the test says, as a new cycle's input arrives (cyclic false: a native subscription of another kind).
type cycProto struct {
	cyclic  bool
	reports chan func([]*pb.Value)
}

func (p *cycProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "cyc"} }
func (p *cycProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *cycProto) Dial(context.Context, string) (driver.Conn, error) {
	return &cycConn{p: p}, nil
}

type cycConn struct {
	plainConn
	p *cycProto
}

func (c *cycConn) Subscribe(_ context.Context, _ []*pb.Item, _ uint32, report func([]*pb.Value)) (func(), error) {
	c.p.reports <- report
	return func() {}, nil
}

func (c *cycConn) Cyclic() bool { return c.p.cyclic }

// withDrivers makes the roles' driver host one of these protocols for the test.
func withDrivers(t *testing.T, ps ...driver.Protocol) {
	was := drivers() // the program's, made now if no test made it yet: the tests after this one have it back
	host = &localHost{h: driver.NewHost("plc", "test", ps...)}
	t.Cleanup(func() { host = was })
}

// A new cycle's input reaches the program at once, not at the device's scan (1 s here) nor after the host gathered
// reports for a while (as a native subscription of another kind is, 20 ms).
func TestANewCyclesInputReachesTheProgramAtOnce(t *testing.T) {
	for _, cyclic := range []bool{true, false} {
		p := &cycProto{cyclic: cyclic, reports: make(chan func([]*pb.Value), 4)}
		withDrivers(t, p)
		env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
		c := newClient(env, "cyc")
		dev := &plc.Node{ID: "d", Name: "IO device", Kind: "device", Type: "generic", Settings: json.RawMessage(`{"scanMs":1000}`),
			Lists: map[string][]json.RawMessage{"points": {clientRow(1, "In", "in", "read")}}}
		if err := c.Apply(t.Context(), &plc.Node{ID: "n", Name: "IO", Kind: "protocol", Type: "x", Children: []*plc.Node{dev}}); err != nil {
			t.Fatal(err)
		}
		var report func([]*pb.Value)
		select {
		case report = <-p.reports:
		case <-time.After(5 * time.Second):
			t.Fatal("not subscribed")
		}
		fastest := time.Hour
		for k := 1.0; k <= 5; k++ {
			began := time.Now()
			report([]*pb.Value{{ItemId: c.devices["d"].points[0].id, V: &pb.Value_D{D: k}, Quality: goodQuality}})
			for v, ok := env.written(1); !ok || v != k; v, ok = env.written(1) {
				if time.Since(began) > time.Second {
					t.Fatalf("input %v not in the program within 1 s", k)
				}
				time.Sleep(100 * time.Microsecond)
			}
			fastest = min(fastest, time.Since(began))
		}
		if cyclic && fastest >= 10*time.Millisecond {
			t.Fatalf("a cycle's input reached the program %v after it came at the fastest", fastest)
		}
		if !cyclic && fastest < 10*time.Millisecond {
			t.Fatalf("a native report reached the program in %v: not gathered (the test sees no difference)", fastest)
		}
		c.Close()
	}
}
