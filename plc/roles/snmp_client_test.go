// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/mod-bee/modbee-fabric/plc"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// snmpAgent is a stand-in SNMPv2c agent on 127.0.0.1: GET answers sysUpTime and sysName.
func snmpAgent(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req, err := (&gosnmp.GoSNMP{}).SnmpDecodePacket(buf[:n])
			if err != nil || req.Community != "public" {
				continue
			}
			for i, v := range req.Variables {
				switch v.Name {
				case ".1.3.6.1.2.1.1.3.0":
					req.Variables[i] = gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.TimeTicks, Value: uint32(4200)}
				case ".1.3.6.1.2.1.1.5.0":
					req.Variables[i] = gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.OctetString, Value: []byte("pump-7")}
				default:
					req.Variables[i] = gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.NoSuchObject}
				}
			}
			req.PDUType = gosnmp.GetResponse
			if out, err := req.MarshalMsg(); err == nil {
				_, _ = pc.WriteToUDP(out, from)
			}
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func snmpRow(v int, name, typ, address string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":%q,"length":20,"addr":0},"address":%q,"access":"read"}`, v, name, typ, address))
}

// The SNMP client: an agent's object read into a variable, and its trap's count and variable binding put into the
// program as the trap comes.
func TestSNMPClientTrapsIntoTheProgram(t *testing.T) {
	agentPort := snmpAgent(t)
	free, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	trapPort := free.LocalAddr().(*net.UDPAddr).Port
	_ = free.Close()
	env := &clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}
	c := newClient(env, "snmp")
	t.Cleanup(c.Close)
	dev := &plc.Node{ID: "sd", Name: "Switch", Kind: "device", Type: "generic",
		Settings: json.RawMessage(fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"version":"v2c","community":"public","trapPort":%d,"scanMs":200}`, agentPort, trapPort)),
		Lists: map[string][]json.RawMessage{"points": {
			snmpRow(1, "Name", "STRING", "1.3.6.1.2.1.1.5.0"),
			snmpRow(2, "LinkDowns", "UDINT", "trap:1.3.6.1.6.3.1.1.5.3"),
			snmpRow(3, "IfIndex", "DINT", "trap:1.3.6.1.6.3.1.1.5.3/1.3.6.1.2.1.2.2.1.1"),
		}}}
	node := &plc.Node{ID: "s", Name: "SNMP", Kind: "protocol", Type: "snmp-client", Children: []*plc.Node{dev}}
	if err := c.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", 10*time.Second, func() bool { s, _ := c.state("sd"); return s == "UP" })
	waitFor(t, "sysName read", 5*time.Second, func() bool { v, _ := env.written(1); return v == "pump-7" })
	waitFor(t, "no linkDown yet", 5*time.Second, func() bool { v, _ := env.written(2); return v == uint64(0) })
	g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(trapPort), Version: gosnmp.Version2c, Community: "public", Timeout: time.Second,
		Context: context.Background()}
	if err := g.Connect(); err != nil {
		t.Fatal(err)
	}
	defer g.Conn.Close()
	if _, err := g.SendTrap(gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{
		{Name: "1.3.6.1.6.3.1.1.4.1.0", Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.6.3.1.1.5.3"},
		{Name: "1.3.6.1.2.1.2.2.1.1", Type: gosnmp.Integer, Value: 5}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the trap in the program", 2*time.Second, func() bool {
		n, _ := env.written(2)
		i, _ := env.written(3)
		return n == uint64(1) && i == int64(5)
	})
}

// batchEnv records how the role writes: each WriteAll as one batch.
type batchEnv struct {
	clientEnv
	batches [][]plc.Value
}

func (e *batchEnv) WriteAll(vals []plc.Value) error {
	e.mu.Lock()
	e.batches = append(e.batches, vals)
	e.mu.Unlock()
	for _, v := range vals {
		_ = e.clientEnv.Write(v.Var, v.Value)
	}
	return nil
}

// A report of the driver goes into the program as one batch (plc.WriteAll): a trap's count with its variable binding.
func TestAReportIsOneBatch(t *testing.T) {
	env := &batchEnv{clientEnv: clientEnv{knxEnv{t: t, values: map[int]any{}, wrote: map[int]any{}}}}
	c := newClient(env, "snmp")
	t.Cleanup(c.Close)
	d := &device{id: "d", name: "Agent"}
	for i, v := range []plc.Var{{V: 2, Name: "LinkDowns", Type: plc.UDINT}, {V: 3, Name: "IfIndex", Type: plc.DINT}} {
		p := &point{id: uint32(i + 1), v: v, access: "read", item: &pb.Item{ItemId: uint32(i + 1)}}
		d.points = append(d.points, p)
		c.byItem[p.id], c.devOf[p.id] = p, d
	}
	c.values([]*pb.Value{{ItemId: 1, Quality: goodQuality, V: &pb.Value_U{U: 1}}, {ItemId: 2, Quality: goodQuality, V: &pb.Value_I{I: 5}}})
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.batches) != 1 || len(env.batches[0]) != 2 {
		t.Fatalf("batches %v", env.batches)
	}
}
