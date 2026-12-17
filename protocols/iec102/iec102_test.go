// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/ree"
	"github.com/otfabric/go-iec60870-5/iec102/server"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "iec-102", func(a string) error {
		_, err := parse(a)
		return err
	})
}

func item(id uint32, address string, w pb.WireType, options ...string) *pb.Item {
	it := &pb.Item{ItemId: id, Address: address, WireType: w}
	if len(options) > 0 {
		it.OptionsJson = options[0]
	}
	return it
}

func TestPointsAreChecked(t *testing.T) {
	for _, it := range []*pb.Item{item(1, "11/1", pb.WireType_UINT32), item(2, "11/1", pb.WireType_JSON, `{"totals":"reset-operational","period":"oldest"}`),
		item(3, "52/sp/3", pb.WireType_BOOL), item(4, "time", pb.WireType_DATETIME), item(5, "tariff/134/stored", pb.WireType_JSON)} {
		if _, err := New().Validate(it); err != nil {
			t.Errorf("%s: %v", it.GetAddress(), err)
		}
	}
	for _, it := range []*pb.Item{item(1, "11/1", pb.WireType_BOOL), item(2, "time", pb.WireType_UINT32),
		item(3, "11/1", pb.WireType_UINT32, `{"totals":"absolute"}`), item(4, "11/1", pb.WireType_UINT32, `{"period":"first"}`)} {
		if _, err := New().Validate(it); err == nil {
			t.Errorf("%s as %s %s was accepted", it.GetAddress(), it.GetWireType(), it.GetOptionsJson())
		}
	}
}

// meter is the library's integrated total station behind a "serial server": record 11 with three hourly periods of
// operational totals 1 and 2 ending in the last hours, the second of them adjusted; record 52 with a single point; the
// REE profile's session, clock and tariffs through its handler.
type meter struct {
	mu     sync.Mutex
	logins []uint32
	clock  iec102.TimeB
	addr   string
}

func (m *meter) HandleASDU(s *server.Server, a *iec102.ASDU) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch b := a.Body.(type) {
	case ree.AccessKey:
		m.logins = append(m.logins, b.Key)
		_ = s.Mirror(a, iec102.CauseActivationCon)
	case ree.SetClock:
		m.clock = b.Time
		_ = s.Mirror(a, iec102.CauseActivationCon)
	case ree.Request:
		switch b.T {
		case ree.C_FS_NA_2:
			_ = s.Mirror(a, iec102.CauseActivationCon)
		case ree.C_TA_VC_2:
			_ = s.Mirror(a, iec102.CauseActivationCon)
			_ = s.Send(iec102.New(iec102.CauseRequest, a.CommonAddr, a.Record, ree.TariffInfo{T: ree.M_TA_VC_2, Records: []ree.TariffRecord{{Addr: 1, ActiveAbs: 4242}}}))
			_ = s.Mirror(a, iec102.CauseActivationTerm)
		default:
			_ = s.Mirror(a, iec102.CauseUnknownType|iec102.CauseNegative)
		}
	default:
		_ = s.Mirror(a, iec102.CauseUnknownType|iec102.CauseNegative)
	}
}

func startMeter(t *testing.T, profile iec102.Profile) *meter {
	t.Helper()
	store := server.NewStore()
	now := time.Now().UTC().Truncate(time.Hour)
	for i := 3; i >= 1; i-- {
		q := iec102.Quality(0)
		if i == 1 {
			q = iec102.QualityAdjusted
		}
		store.AddPeriod(11, iec102.IntegratedTotals{T: iec102.M_IT_TG_2, Time: iec102.TimeAOf(now.Add(-time.Duration(i-1)*time.Hour), nil),
			Totals: []iec102.IntegratedTotal{{Addr: 1, Value: uint32(1000 * (4 - i)), Quality: q}, {Addr: 2, Value: uint32(10 * (4 - i))}}})
	}
	store.AddSinglePoints(52, iec102.SinglePoint{Addr: 3, On: true, Time: iec102.TimeBOf(now, nil)})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &meter{addr: l.Addr().String()}
	var srv *server.Server
	var mu sync.Mutex
	go func() {
		c, err := l.Accept()
		_ = l.Close()
		if err != nil {
			return
		}
		s, err := server.New(c, server.Config{LinkAddr: 1, CommonAddr: 7, Params: iec102.Params{Profile: profile}, Store: store, Handler: m,
			ProductSpec: iec102.ProductSpec{Standard: 42, Manufacturer: 33, Product: 20261115}, Clock: func() time.Time { return now }})
		if err != nil {
			_ = c.Close()
			return
		}
		mu.Lock()
		srv = s
		mu.Unlock()
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		if srv != nil {
			_ = srv.Close()
		}
	})
	return m
}

func dial(t *testing.T, m *meter, extra map[string]any) drv.Conn {
	t.Helper()
	host, port, _ := net.SplitHostPort(m.addr)
	cfg := map[string]any{"transport": "tcp", "host": host, "port": json.Number(port), "linkAddress": 1, "commonAddress": 7,
		"linkTimeoutMs": 300, "pollMs": 10, "timeoutMs": 5000}
	for k, v := range extra {
		cfg[k] = v
	}
	b, _ := json.Marshal(cfg)
	c, err := New().Dial(context.Background(), string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestTotalsReadTheNewestPeriodWithItsEndAndQuality(t *testing.T) {
	m := startMeter(t, nil)
	c := dial(t, m, nil)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "11/1", pb.WireType_UINT32), item(2, "11/2", pb.WireType_JSON),
		item(3, "11/1", pb.WireType_UINT32, `{"period":"oldest"}`), item(4, "52/sp/3", pb.WireType_BOOL), item(5, "product", pb.WireType_JSON),
		item(6, "time", pb.WireType_DATETIME), item(7, "11/9", pb.WireType_UINT32), item(8, "11/1", pb.WireType_UINT32, `{"totals":"accounting"}`)})
	if err != nil {
		t.Fatal(err)
	}
	newest := time.Now().UTC().Truncate(time.Hour).UnixMilli()
	if v := vals[0]; v.GetU() != 3000 || v.GetQuality() != drv.QualityLastKnown || v.GetSourceTsMs() != newest {
		t.Errorf("11/1: %v (want 3000, adjusted, at %d)", v, newest)
	}
	if !strings.Contains(vals[1].GetJson(), `"value":30`) || !strings.Contains(vals[1].GetJson(), `"periodEnd"`) {
		t.Errorf("11/2 as JSON: %s", vals[1].GetJson())
	}
	if v := vals[2]; v.GetU() != 1000 || v.GetQuality() != drv.QualityGood {
		t.Errorf("11/1, the oldest period: %v", v)
	}
	if !vals[3].GetB() {
		t.Errorf("52/sp/3: %v", vals[3])
	}
	if !strings.Contains(vals[4].GetJson(), `"manufacturer":33`) {
		t.Errorf("product: %s", vals[4].GetJson())
	}
	if vals[5].GetQuality() != drv.QualityGood || vals[5].GetI() != newest {
		t.Errorf("time: %v", vals[5])
	}
	for _, v := range vals[6:] {
		if v.GetQuality() != drv.QualityBad {
			t.Errorf("a total the meter does not hold read: %v", v)
		}
	}
	if w, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(6, "time", pb.WireType_DATETIME), Value: drv.ToValue(6, int64(0), 0)}}); w[0].GetOk() {
		t.Error("the standard profile set the clock")
	}
}

// A subscription passes on every period of the time read, oldest first, each stamped with its end.
func TestASubscriptionFillsTheHistory(t *testing.T) {
	m := startMeter(t, nil)
	c := dial(t, m, nil)
	got := make(chan []*pb.Value, 8)
	stop, err := c.(drv.Subscriber).Subscribe(context.Background(), []*pb.Item{item(1, "11/1", pb.WireType_UINT32)}, 60000, func(v []*pb.Value) { got <- v })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case v := <-got:
		if len(v) != 3 || v[0].GetU() != 1000 || v[2].GetU() != 3000 || v[0].GetSourceTsMs() >= v[2].GetSourceTsMs() {
			t.Fatalf("periods: %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was passed on")
	}
}

// The REE profile opens a session with the access key around each request, sets the clock and reads tariffs.
func TestTheREEProfile(t *testing.T) {
	m := startMeter(t, ree.Profile)
	c := dial(t, m, map[string]any{"profile": "ree", "accessKey": 7})
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "11/1", pb.WireType_UINT32), item(2, "tariff/134", pb.WireType_JSON)})
	if err != nil {
		t.Fatal(err)
	}
	if vals[0].GetU() != 3000 || !strings.Contains(vals[1].GetJson(), `"activeAbsolute":4242`) {
		t.Fatalf("11/1 %v, tariff/134 %s", vals[0], vals[1].GetJson())
	}
	at := time.Date(2026, 1, 15, 10, 20, 30, 0, time.UTC)
	if w, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: item(3, "time", pb.WireType_DATETIME), Value: drv.ToValue(3, at.UnixMilli(), 0)}}); !w[0].GetOk() {
		t.Fatalf("set clock: %s", w[0].GetError())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.logins) < 2 || m.logins[0] != 7 {
		t.Errorf("logins %v", m.logins)
	}
	if got, _ := m.clock.Time(nil); !got.Equal(at) {
		t.Errorf("the meter's clock was set to %v", got)
	}
}

func TestNoMeterIsADialError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			time.Sleep(3 * time.Second)
			_ = c.Close()
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	_, err = New().Dial(context.Background(), `{"transport":"tcp","host":"`+host+`","port":`+port+`,"linkAddress":4,"linkTimeoutMs":100,"timeoutMs":1000}`)
	if err == nil || !strings.Contains(err.Error(), "link address 4") {
		t.Fatalf("dial: %v", err)
	}
}
