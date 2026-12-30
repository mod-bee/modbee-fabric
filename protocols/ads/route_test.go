// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/discovery"
	"github.com/otfabric/go-ads/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// ownHost is an address of this machine that nothing else answers at.
const ownHost = "127.0.0.77"

// guarded is a controller that names itself over UDP and lets nobody in until its route was asked for with the right
// user: its TCP port leads to a server without the route, then to one that has it.
func guarded(t *testing.T) (*plc, *atomic.Pointer[discovery.RouteRequest]) {
	t.Helper()
	udp, err := net.ListenPacket("udp4", net.JoinHostPort(ownHost, "48899"))
	if err != nil {
		t.Skipf("this machine has no address %s to itself: %v", ownHost, err)
	}
	open := startPLC(t)
	shut := startPLC(t, server.WithRoute(ams.NetID{192, 0, 2, 99, 1, 1}, netip.MustParseAddr("127.0.0.1")))
	var asked atomic.Pointer[discovery.RouteRequest]
	res, err := discovery.NewResponder(discovery.Info{NetID: plcAddr.NetID, Name: "CX-Pump", Version: discovery.Version{Major: 3, Minor: 1, Build: 4024}},
		func(_ context.Context, r discovery.RouteRequest) error {
			if r.UserName != "Administrator" || r.Password != "1" {
				return adscodec.CodeInvalidAccess
			}
			asked.Store(&r)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = res.Serve(udp) }()
	t.Cleanup(func() { _ = res.Close() })
	ln, err := net.Listen("tcp", net.JoinHostPort(ownHost, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	without, with := shut.port, open.port
	go func() {
		for {
			from, err := ln.Accept()
			if err != nil {
				return
			}
			port := without
			if asked.Load() != nil {
				port = with
			}
			to, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(from, to); _ = from.Close() }()
			go func() { _, _ = io.Copy(to, from); _ = to.Close() }()
		}
	}()
	open.port = ln.Addr().(*net.TCPAddr).Port
	return open, &asked
}

func TestAddsItsRouteWithAUserOfTheController(t *testing.T) {
	p, asked := guarded(t)
	key := func(more map[string]any) string {
		more["host"], more["timeoutMs"] = ownHost, 700
		if more["targetAmsNetId"] == nil {
			more["targetAmsNetId"] = "" // the controller is asked for it
		}
		c, err := New().Dial(t.Context(), p.config(more))
		if err == nil {
			defer func() { _ = c.Close() }()
			if got := readOne(t, c, item("MAIN.nCount", pb.WireType_INT16, 1)); got != int64(-7) {
				t.Errorf("read %v", got)
			}
			return ""
		}
		var pr *drv.Problem
		if !errors.As(err, &pr) {
			t.Errorf("%v: %v", more, err)
			return err.Error()
		}
		if pr.Values["gateway"] != "192.0.2.20.1.1" {
			t.Errorf("%v: the gateway's Net ID is not named: %v", more, pr.Values)
		}
		return pr.Key
	}
	if k := key(map[string]any{}); k != "ads-route" {
		t.Errorf("without a user: %q", k)
	}
	if k := key(map[string]any{"routeUser": "Administrator", "routePassword": "wrong"}); k != "ads-password" {
		t.Errorf("a wrong password: %q", k)
	}
	if k := key(map[string]any{"routeUser": "Administrator", "routePassword": "1"}); k != "" {
		t.Errorf("the right one: %q", k)
	}
	if r := asked.Load(); r == nil || r.NetID != (ams.NetID{192, 0, 2, 20, 1, 1}) || r.Name != "ModBee gateway" {
		t.Errorf("the route asked for: %v", r)
	}
	if k := key(map[string]any{}); k != "" {
		t.Errorf("once the route is there, without a user: %q", k)
	}
	if k := key(map[string]any{"targetAmsNetId": "9.9.9.9.1.1"}); k != "ads-net-id" {
		t.Errorf("another controller's Net ID: %q", k)
	}
}

func TestFindsAController(t *testing.T) {
	guarded(t)
	var got []*pb.DiscoveredDevice
	err := New().Discover(t.Context(), &pb.DiscoverRequest{ConfigJson: `{"address":"` + ownHost + `"}`, TimeoutMs: 300}, func(d *pb.DiscoveredDevice) error { got = append(got, d); return nil })
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	if got[0].GetName() != "CX-Pump" || got[0].GetConfigJson() != `{"host":"127.0.0.77","targetAmsNetId":"192.0.2.10.1.1","targetAmsPort":851}` ||
		got[0].GetDescription() != "TwinCAT 3.1.4024, AMS 192.0.2.10.1.1" {
		t.Error(got[0])
	}
}

// Scan classes read, a person writes and the program is changed, all at once: no reader takes a value apart by the
// types of another program, and none is left out.
func TestReadsWhileTheProgramIsChanged(t *testing.T) {
	p := startPLC(t)
	c := dialPLC(t, p)
	want := `{"aLimits":[1,2],"eMode":1,"fSpeed":50,"nStarts":3,"sTag":"M1"}`
	done := make(chan struct{})
	var wg sync.WaitGroup
	// The simulated controller locks itself up when variables are opened while its program is replaced: a change waits
	// for the reads that run, and the readers find it at their next one.
	var changing sync.RWMutex
	for range 4 {
		wg.Go(func() {
			pl := c.Plan([]*pb.Item{item("MAIN.stMotor", pb.WireType_JSON, 1), item("MAIN.aValues", pb.WireType_INT16, 10)})
			for {
				select {
				case <-done:
					return
				default:
				}
				changing.RLock()
				v, err := pl.Read(t.Context())
				changing.RUnlock()
				if err != nil {
					t.Error(err)
					return
				}
				if v[0].GetQuality() == drv.QualityGood && v[0].GetJson() != want {
					t.Errorf("torn: %v", v[0])
					return
				}
			}
		})
	}
	wide := uint32(0)
	for n := uint32(1); n <= 30; n++ {
		wide = 4 - wide
		change := server.Program{Types: plcTypes(wide), Writable: true, Set: []server.Value{{Name: changeCount, Data: le32(n)}}}
		for _, s := range plcSymbols(int(wide)) {
			change.Symbols = append(change.Symbols, adscodec.Symbol{Name: s.Name, Type: s.Type, Size: uint32(len(s.Data))})
			change.Values = append(change.Values, server.Value{Name: s.Name, Data: s.Data})
		}
		changing.Lock()
		_, err := p.OnlineChange(change)
		changing.Unlock()
		if err != nil {
			t.Error(err)
			break
		}
		if e := write(t, c, item("MAIN.nCount", pb.WireType_INT16, 1), int64(n)); e != "" && !strings.Contains(e, "write again") {
			t.Errorf("a write in the middle of a change: %s", e)
		}
	}
	close(done)
	wg.Wait()
	if got := readOne(t, c, item("MAIN.stMotor", pb.WireType_JSON, 1)); got != want {
		t.Errorf("at the end: %v", got)
	}
}
