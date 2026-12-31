// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/server"

	"github.com/mod-bee/modbee-fabric/plc"
)

func adsRow(v int, name, typ, address, access string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"variable":{"v":%d,"name":%q,"type":%q,"length":20,"addr":0},"address":%q,"access":%q}`, v, name, typ, address, access))
}

// The ADS client: a Beckhoff controller's variables by name into the program's, and the program's into them; and a
// controller that is gone and back gets the program's value again.
func TestADSClientReadsAndWritesABeckhoffController(t *testing.T) {
	netID := ams.NetID{127, 0, 0, 1, 1, 1}
	start := func(addr string) (*server.Server, net.Listener) {
		s, err := server.New(ams.Addr{NetID: netID, Port: 851}, server.InsecureAllowAnyClient())
		if err != nil {
			t.Fatal(err)
		}
		for _, sym := range []server.Symbol{
			{Name: "MAIN.fSpeed", Type: "REAL", Writable: true, Data: binary.LittleEndian.AppendUint32(nil, math.Float32bits(12.5))},
			{Name: "MAIN.nSetpoint", Type: "INT", Writable: true, Data: []byte{0, 0}},
			{Name: "MAIN.bRun", Type: "BOOL", Writable: true, Data: []byte{1}},
		} {
			if err := s.AddSymbol(sym); err != nil {
				t.Fatal(err)
			}
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = s.Serve(l) }()
		return s, l
	}
	s, l := start("127.0.0.1:0")
	addr := l.Addr().(*net.TCPAddr)
	setpoint := func(s *server.Server) int16 {
		b, err := s.Value("MAIN.nSetpoint")
		if err != nil || len(b) != 2 {
			return -1
		}
		return int16(binary.LittleEndian.Uint16(b))
	}
	env := &clientEnv{knxEnv{t: t, values: map[int]any{3: int64(7)}, wrote: map[int]any{}}}
	c := newClient(env, "ads")
	t.Cleanup(c.Close)
	dev := &plc.Node{ID: "bd", Name: "Line", Kind: "device", Type: "generic",
		Settings: json.RawMessage(fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"targetAmsNetId":%q,"targetAmsPort":851,"timeoutMs":1000,"scanMs":100}`, addr.Port, netID.String())),
		Lists: map[string][]json.RawMessage{"points": {
			adsRow(1, "Speed", "REAL", "MAIN.fSpeed", "read"),
			adsRow(2, "Running", "BOOL", "MAIN.bRun", "read"),
			adsRow(3, "Setpoint", "INT", "MAIN.nSetpoint", "write"),
		}}}
	node := &plc.Node{ID: "b", Name: "ADS", Kind: "protocol", Type: "ads-client", Children: []*plc.Node{dev}}
	if err := c.Apply(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", 10*time.Second, func() bool { s, _ := c.state("bd"); return s == "UP" })
	waitFor(t, "the speed read", 5*time.Second, func() bool { v, _ := env.written(1); return v == 12.5 })
	waitFor(t, "running read", 5*time.Second, func() bool { v, _ := env.written(2); return v == true })
	waitFor(t, "the set point written", 5*time.Second, func() bool { return setpoint(s) == 7 })
	_ = s.Close()
	waitFor(t, "the loss seen", 15*time.Second, func() bool { s, _ := c.state("bd"); return s != "UP" })
	s2, _ := start(addr.String())
	t.Cleanup(func() { _ = s2.Close() })
	waitFor(t, "the set point written again", 20*time.Second, func() bool { return setpoint(s2) == 7 })
}
