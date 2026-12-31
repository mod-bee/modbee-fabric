// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/doip"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// onEthernet runs f with a connection to a control unit (1001) over the network.
func onEthernet(t *testing.T, settings map[string]any, f func(c *conn, e *ecu, s *doip.Server)) {
	t.Helper()
	e := &ecu{session: 1, dids: map[uint16][]byte{0xF190: []byte("WVWZZZ1JZ3W386752"), 0x0200: {0x12, 0x34}}, needs: map[uint16]byte{0x0200: 3}, locked: map[uint16]bool{},
		pids: map[byte][]byte{0: {0x18, 0x18, 0, 0}, 0x05: {0x7B}, 0x0C: {0x1A, 0xF8}}, faults: []Fault{{Code: [3]byte{0x03, 0x01, 0x11}, Status: StatusActive | StatusConfirmed}}}
	s, err := doip.Listen(doip.ServerConfig{Unit: 0x1001, VIN: "WVWZZZ1JZ3W386752", Testers: 1, Serve: func(ctx context.Context, from *doip.Tester) {
		for {
			q, err := from.Receive(ctx)
			if err != nil {
				return
			}
			e.mu.Lock()
			e.asked = append(e.asked, q.Data)
			a := e.answer(q.Data)
			if e.off {
				a = nil
			}
			e.mu.Unlock()
			if a != nil {
				_ = from.Send(ctx, a)
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	config := map[string]any{"transport": "ethernet", "doipHost": "127.0.0.1", "doipPort": s.Port(), "timeoutMs": 300}
	maps.Copy(config, settings)
	text, _ := json.Marshal(config)
	c, err := New().Dial(t.Context(), string(text))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f(c.(*conn), e, s)
}

func TestOverEthernet(t *testing.T) {
	onEthernet(t, map[string]any{"session": 3}, func(c *conn, e *ecu, _ *doip.Server) {
		// It names no control unit: it is the one that answers there.
		same(t, read(t, c, item("did:F190", text), item("did:0200", u16), item("did:0200@1001", u16), item("pid:0C", f64), item("faults:active", text), item("did:F190@1002", text), item("did:F190@7E0", text)),
			"WVWZZZ1JZ3W386752", uint64(0x1234), uint64(0x1234), 1726.0, "P0301-11", bad, bad)
		if why := write(t, c, "did:0200", u16, uint64(7)); why != "" {
			t.Error(why)
		}
		same(t, read(t, c, item("did:0200", u16)), uint64(7))
		if why := write(t, c, "did:F190@7E0", text, "A"); !strings.Contains(why, "four hexadecimal digits") {
			t.Errorf("a CAN identifier over Ethernet: %s", why)
		}
		if why := write(t, c, "did:0200@1002", u16, uint64(1)); !strings.Contains(why, "1002") {
			t.Errorf("a control unit that is not there: %s", why)
		}
		e.set(func() { e.off = true })
		it := item("did:F190", text)
		if _, err := c.Read(t.Context(), []*pb.Item{it}); err == nil || !strings.Contains(err.Error(), "does not answer (1001") {
			t.Errorf("a silent control unit: %v", err)
		}
		e.set(func() { e.off = false })
		same(t, read(t, c, item("did:F190", text)), "WVWZZZ1JZ3W386752")
	})
}

func TestBrowsingOverEthernet(t *testing.T) {
	onEthernet(t, nil, func(c *conn, _ *ecu, _ *doip.Server) {
		var units []string
		if err := c.Browse(t.Context(), &pb.BrowseRequest{Depth: 1}, func(n *pb.BrowseNode) error {
			units = append(units, n.Address)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(units, func(n string) bool { return strings.Contains(n, "1001") }) {
			t.Fatalf("%v", units)
		}
	})
}

func TestTheVehicleGoes(t *testing.T) {
	onEthernet(t, nil, func(c *conn, _ *ecu, s *doip.Server) {
		same(t, read(t, c, item("did:F190", text)), "WVWZZZ1JZ3W386752")
		_ = s.Close()
		until := time.Now().Add(3 * time.Second)
		for {
			it := item("did:F190", text)
			it.ItemId = 1
			_, err := c.Read(t.Context(), []*pb.Item{it})
			if err != nil {
				return // the gateway connects again
			}
			if time.Now().After(until) {
				t.Fatal("reading goes on without a vehicle")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func TestEthernetSettings(t *testing.T) {
	for say, config := range map[string]string{
		"address is not set":       `{"transport":"ethernet"}`,
		"four hexadecimal digits":  `{"transport":"ethernet","doipHost":"10.0.0.5","doipTarget":"7E0"}`,
		"logical address over":     `{"interface":"can0","unit":"1001"}`,
		"routing activation is 0 ": `{"transport":"ethernet","doipHost":"10.0.0.5","doipActivation":300}`,
	} {
		if _, err := New().Dial(t.Context(), config); err == nil || !strings.Contains(err.Error(), say) {
			t.Errorf("%s: %v", say, err)
		}
	}
	id, err := ParseID("0x1001")
	if err != nil || !id.Logical || id.String() != "1001" || id.Name() != "" {
		t.Errorf("%+v %v", id, err)
	}

}
