// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadrserver

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/mod-bee/modbee-fabric/protocols/openadr"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type fakeCore struct {
	mu     sync.Mutex
	cfg    Config
	writes []string
}

func (f *fakeCore) Config(context.Context) (Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg, nil
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, client string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, fmt.Sprintf("%s=%v by %s", tagID, v, client))
	return nil
}

func (f *fakeCore) wrote() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 8 s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The gateway's own VEN driver against the gateway's VTN: a tag's value is a program's live payload, a change reaches
// the VEN by WebSocket, a report it sends is written to its tag, and a tag gone bad ends the event.
func TestTheVTN(t *testing.T) {
	cfg := Config{Version: 1, WebSocket: true,
		Clients:  []Client{{ID: "ven-a", Secret: "ven-a-secret", Role: "ven", VenName: "site-a", Targets: []string{"g1"}}},
		Programs: []Program{{Name: "tariff", Payloads: []Payload{{Type: "PRICE", TagID: "t1", Units: "KWH", Currency: "EUR"}}, Reports: []Report{{Type: "USAGE", TagID: "t2"}}}}}
	core := &fakeCore{cfg: cfg}
	s := New(core, slog.Default())
	if err := s.Start("127.0.0.1:0", cfg, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	s.SetValues([]northbound.Value{{ID: "t1", V: 0.3, Q: 192}})

	ven, err := openadr.New().Dial(context.Background(), fmt.Sprintf(`{"url":"http://%s","clientId":"ven-a","clientSecret":"ven-a-secret","venName":"site-a","refreshSeconds":3600,"notifications":"websocket"}`, s.Addr()))
	if err != nil {
		// The program may not be published yet when the VEN first looks: it refreshes on a notification.
		t.Fatal(err)
	}
	defer ven.Close()
	price := &pb.Item{ItemId: 1, Address: "event/tariff/PRICE", WireType: pb.WireType_FLOAT64, BitIndex: -1}
	active := &pb.Item{ItemId: 2, Address: "program/tariff/active", WireType: pb.WireType_BOOL, BitIndex: -1}
	read := func(it *pb.Item) any {
		v, err := ven.Read(context.Background(), []*pb.Item{it})
		if err != nil || v[0].GetQuality() != drv.QualityGood {
			return nil
		}
		x, _ := drv.FromValue(v[0])
		return x
	}
	// A VEN that looked before the program was there sees it once the gateway publishes the next change.
	s.SetValues([]northbound.Value{{ID: "t1", V: 0.42, Q: 192}})
	until(t, "the new price", func() bool { return read(price) == 0.42 })

	// Nothing changes: the gateway does not read the VTN through.
	time.Sleep(200 * time.Millisecond)
	idle := s.passes.Load()
	time.Sleep(2500 * time.Millisecond)
	if n := s.passes.Load() - idle; n != 0 {
		t.Fatalf("%d passes over the VTN with nothing changed", n)
	}
	res, err := ven.Write(context.Background(), []*pb.WriteItem{{Item: &pb.Item{ItemId: 3, Address: "report/tariff/USAGE", WireType: pb.WireType_FLOAT64, BitIndex: -1},
		Value: &pb.Value{V: &pb.Value_D{D: 7.5}}}})
	if err != nil || !res[0].GetOk() {
		t.Fatalf("report %v %v", res, err)
	}
	// A report is written to its tag as the VEN sends it.
	sent := time.Now()
	until(t, "the report written to its tag", func() bool {
		w := core.wrote()
		return len(w) == 1 && w[0] == "t2=7.5 by site-a"
	})
	if took := time.Since(sent); took > 300*time.Millisecond {
		t.Errorf("the report reached its tag after %v", took)
	}

	s.SetValues([]northbound.Value{{ID: "t1", V: nil, Q: 512}})
	until(t, "the event ended", func() bool { return read(active) == false })

	st := s.Status()
	if st["programs"] != 1 || st["vens"] != 1 || st["reports"] != 1 {
		t.Fatalf("status %v", st)
	}
	// A program taken off the card is taken off the VTN.
	cfg.Programs, cfg.Version = nil, 2
	s.SetConfig(cfg)
	until(t, "the program gone", func() bool { return s.Status()["programs"] == 0 })
}

// A wrong secret is refused, and counted.
func TestRefused(t *testing.T) {
	cfg := Config{Version: 1, Clients: []Client{{ID: "ven-a", Secret: "right", Role: "ven", VenName: "a"}}}
	s := New(&fakeCore{cfg: cfg}, slog.Default())
	if err := s.Start("127.0.0.1:0", cfg, ""); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if _, err := openadr.New().Dial(context.Background(), fmt.Sprintf(`{"url":"http://%s","clientId":"ven-a","clientSecret":"wrong","venName":"a","timeoutMs":2000}`, s.Addr())); err == nil {
		t.Fatal("a wrong secret was let in")
	}
}
