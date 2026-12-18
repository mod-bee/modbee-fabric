// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/server"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestAddressCasesAgreeWithTheCatalog(t *testing.T) {
	addresscases.Check(t, "iec-103", func(a string) error {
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
	for _, it := range []*pb.Item{item(1, "160/16", pb.WireType_BOOL), item(2, "160/148/2", pb.WireType_FLOAT32),
		item(3, "generic/1/2", pb.WireType_FLOAT32, `{"kod":"description"}`), item(4, "160/disturbance/7", pb.WireType_JSON),
		item(5, "clock-sync", pb.WireType_DATETIME)} {
		if _, err := New().Validate(it); err != nil {
			t.Errorf("%s: %v", it.GetAddress(), err)
		}
	}
	for _, it := range []*pb.Item{item(1, "160/148/2", pb.WireType_BOOL), item(2, "160/disturbances", pb.WireType_FLOAT32),
		item(3, "generic/1/2", pb.WireType_STRING, `{"kod":"colour"}`), item(4, "identification", pb.WireType_INT32)} {
		if _, err := New().Validate(it); err == nil {
			t.Errorf("%s as %s was accepted", it.GetAddress(), it.GetWireType())
		}
	}
}

const fun = iec103.FunOvercurrent

// relay is a protection device of the library's server behind a "serial server": indications 160/16 (ON) and 160/17,
// measurands II at 160/148, a general command on 160/16, generic entries 1/1 (read only) and 1/2 (a writable float),
// and one recorded disturbance (fault 7).
type relay struct {
	mu      sync.Mutex
	dpi     map[iec103.InfoNumber]iec103.DPI
	generic map[iec103.GIN]iec103.Value
	clock   time.Time
	addr    string
	srv     *server.Server
	// lists counts the lists of recorded disturbances sent; second adds fault 8 to them.
	lists, second atomic.Int32
}

func (r *relay) server() *server.Server {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.srv
}

func (r *relay) HandleASDU(s *server.Server, a *iec103.ASDU) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch b := a.Body.(type) {
	case iec103.GIInit:
		_ = s.AnswerGI(a,
			iec103.New(0, s.CommonAddr(), fun, 16, iec103.TimeTagged{DPI: r.dpi[16], Time: s.Now()}),
			iec103.New(0, s.CommonAddr(), fun, 17, iec103.TimeTagged{DPI: r.dpi[17], Time: s.Now()}))
	case iec103.GeneralCommand:
		if a.Inf != 16 {
			_ = s.AckCommand(a, false)
			return
		}
		r.dpi[16] = b.DCO
		_ = s.AckCommand(a, true)
		_ = s.Event(iec103.CauseRemoteOperation, a.Fun, a.Inf, b.DCO)
	case iec103.GenericCommand:
		switch a.Inf {
		case iec103.InfReadEntry:
			it := b.Items[0]
			v, ok := r.generic[it.GIN]
			if !ok || (it.KOD != iec103.KODActualValue && it.KOD != iec103.KODDescription) {
				_ = s.GenericAnswer(a, iec103.CauseGenericReadInvalid, iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: iec103.Reply(iec103.GRCNotExist)})
				return
			}
			if it.KOD == iec103.KODDescription {
				v = iec103.ASCII(map[uint8]string{1: "RATED I", 2: "PICKUP I>"}[it.GIN.Entry])
			}
			_ = s.GenericAnswer(a, iec103.CauseGenericReadValid, iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: v})
		case iec103.InfReadDirectory:
			gin := b.Items[0].GIN
			_ = s.GenericIdentAnswer(a, iec103.CauseGenericReadValid, gin,
				iec103.DescElement{KOD: iec103.KODActualValue, Value: r.generic[gin]},
				iec103.DescElement{KOD: iec103.KODDescription, Value: iec103.ASCII("PICKUP I>")})
		case iec103.InfReadHeadings:
			_ = s.GenericAnswer(a, iec103.CauseGenericReadValid, iec103.DataSet{GIN: iec103.GIN{Group: 1}, KOD: iec103.KODDescription, Value: iec103.ASCII("SETTINGS")})
		case iec103.InfReadGroup:
			_ = s.GenericAnswer(a, iec103.CauseGenericReadValid,
				iec103.DataSet{GIN: iec103.GIN{Group: 1, Entry: 1}, KOD: iec103.KODDescription, Value: iec103.ASCII("RATED I")},
				iec103.DataSet{GIN: iec103.GIN{Group: 1, Entry: 2}, KOD: iec103.KODDescription, Value: iec103.ASCII("PICKUP I>")})
		case iec103.InfGenericGI:
			_ = s.AnswerGenericGI(a, iec103.DataSet{GIN: iec103.GIN{Group: 1, Entry: 1}, KOD: iec103.KODActualValue, Value: r.generic[iec103.GIN{Group: 1, Entry: 1}]})
		}
	case iec103.GenericData:
		if a.Inf != iec103.InfWriteExecute {
			return
		}
		for _, x := range b.Sets {
			if x.GIN.Entry != 2 {
				_ = s.GenericAnswer(a, iec103.CauseGenericWriteNack, iec103.DataSet{GIN: x.GIN, KOD: x.KOD, Value: iec103.Reply(iec103.GRCReadOnly)})
				return
			}
			r.generic[x.GIN] = x.Value
		}
		_ = s.GenericAnswer(a, iec103.CauseGenericWriteAck)
	}
}

type records struct {
	rec *iec103.Disturbance
	r   *relay
}

func (r records) List() []iec103.RecordedFault {
	r.r.lists.Add(1)
	l := []iec103.RecordedFault{{FAN: 7, SOF: iec103.SOFTrip, Time: cp.Timestamp{Time: time.Date(2026, 10, 9, 15, 30, 0, 12e6, time.UTC)}}}
	if r.r.second.Load() != 0 {
		l = append(l, iec103.RecordedFault{FAN: 8, SOF: iec103.SOFTrip, Time: cp.Timestamp{Time: time.Date(2026, 10, 9, 15, 31, 0, 0, time.UTC)}})
	}
	return l
}
func (r records) Record(fan uint16) (*iec103.Disturbance, bool) { return r.rec, fan == 7 }
func (records) Transmitted(uint16, bool)                        {}

func startRelay(t *testing.T) *relay {
	t.Helper()
	rec := &iec103.Disturbance{Fun: fun, TOV: iec103.TOVInstantaneous, FAN: 7, NOF: 3, Interval: 1000,
		Start: cp.Timestamp{Time: time.Date(1, 1, 1, 15, 30, 0, 0, time.UTC)},
		Tags:  []iec103.TagChange{{Pos: 0, Tag: iec103.Tag{Fun: fun, Inf: 84, DPI: iec103.DPIOff}}, {Pos: 12, Tag: iec103.Tag{Fun: fun, Inf: 84, DPI: iec103.DPIOn}}}}
	for _, acc := range []uint8{iec103.ACCIL1, iec103.ACCIL2} {
		ch := iec103.Channel{ACC: acc, RPV: 600, RSV: 1, RFA: 1}
		for i := range 40 {
			ch.Values = append(ch.Values, int16(i*100))
		}
		rec.Channels = append(rec.Channels, ch)
	}
	r := &relay{dpi: map[iec103.InfoNumber]iec103.DPI{16: iec103.DPIOn, 17: iec103.DPIOff},
		generic: map[iec103.GIN]iec103.Value{{Group: 1, Entry: 1}: iec103.Uints(iec103.DataUint, 2, 1000), {Group: 1, Entry: 2}: iec103.Float32s(1.5)}}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = l.Addr().String()
	var srv *server.Server
	var mu sync.Mutex
	go func() {
		c, err := l.Accept()
		_ = l.Close()
		if err != nil {
			return
		}
		s, err := server.New(c, server.Config{LinkAddr: 1, Fun: fun, Identification: iec103.IdentificationOf(2, "OTFAB103", [4]byte{1, 2, 3, 4}),
			Handler: r, Disturbances: records{rec, r}, OnTimeSync: func(t time.Time, _ bool) { r.mu.Lock(); r.clock = t; r.mu.Unlock() }})
		if err != nil {
			_ = c.Close()
			return
		}
		mu.Lock()
		srv = s
		mu.Unlock()
		r.mu.Lock()
		r.srv = s
		r.mu.Unlock()
		// Measurands II as class 2 data, cyclically.
		for i := 0; i < 200; i++ {
			if s.Send(iec103.New(iec103.CauseCyclic, s.CommonAddr(), fun, iec103.InfMeasurandsIVPQf, iec103.Measurands{Set2: true,
				Values: []iec103.MEA{{Raw: 2048}, {Raw: 1024, Overflow: true}, {Raw: 0, Error: true}}}), server.Class2) != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		if srv != nil {
			_ = srv.Close()
		}
	})
	return r
}

func dial(t *testing.T, r *relay, extra map[string]any) drv.Conn {
	t.Helper()
	host, port, _ := net.SplitHostPort(r.addr)
	cfg := map[string]any{"transport": "tcp", "host": host, "port": json.Number(port), "linkAddress": 1, "linkTimeoutMs": 300, "pollMs": 10, "timeoutMs": 5000}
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

func write(c drv.Conn, it *pb.Item, v any) *pb.WriteStatus {
	st, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0)}})
	return st[0]
}

func TestARelaysPointsCommandsAndFunctions(t *testing.T) {
	r := startRelay(t)
	c := dial(t, r, map[string]any{"startGenericInterrogation": true})
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "160/16", pb.WireType_BOOL), item(2, "160/17", pb.WireType_UINT8),
		item(3, "160/148/1", pb.WireType_FLOAT32), item(4, "160/148/2", pb.WireType_FLOAT32), item(5, "160/148/3", pb.WireType_FLOAT32),
		item(6, "identification", pb.WireType_JSON), item(7, "160/99", pb.WireType_UINT8)})
	if err != nil {
		t.Fatal(err)
	}
	if !vals[0].GetB() || vals[1].GetU() != 1 {
		t.Errorf("indications: %v %v", vals[0], vals[1])
	}
	if vals[2].GetD() != 0.5 || vals[2].GetQuality() != drv.QualityGood || vals[3].GetQuality() != drv.QualityLastKnown || vals[4].GetQuality() != drv.QualityBad {
		t.Errorf("measurands: %v %v %v", vals[2], vals[3], vals[4])
	}
	if !strings.Contains(vals[5].GetJson(), `"manufacturer":"OTFAB103"`) {
		t.Errorf("identification: %s", vals[5].GetJson())
	}
	if vals[6].GetQuality() != drv.QualityBad {
		t.Errorf("a point the relay never reports read: %v", vals[6])
	}

	if w := write(c, item(1, "160/16", pb.WireType_BOOL), false); !w.GetOk() {
		t.Fatalf("general command: %s", w.GetError())
	}
	deadline := time.Now().Add(5 * time.Second)
	for v, _ := c.Read(context.Background(), []*pb.Item{item(1, "160/16", pb.WireType_BOOL)}); v[0].GetB(); v, _ = c.Read(context.Background(), []*pb.Item{item(1, "160/16", pb.WireType_BOOL)}) {
		if time.Now().After(deadline) {
			t.Fatal("the change of state did not come")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if w := write(c, item(2, "160/17", pb.WireType_BOOL), true); w.GetOk() {
		t.Fatal("a command the relay refuses was taken")
	}

	for _, f := range []string{"interrogation", "generic-interrogation", "clock-sync"} {
		if w := write(c, item(3, f, pb.WireType_DATETIME), int64(0)); !w.GetOk() {
			t.Errorf("%s: %s", f, w.GetError())
		}
		if v, _ := c.Read(context.Background(), []*pb.Item{item(3, f, pb.WireType_DATETIME)}); v[0].GetQuality() != drv.QualityGood {
			t.Errorf("%s does not read as done: %v", f, v[0])
		}
	}
	r.mu.Lock()
	clock := r.clock
	r.mu.Unlock()
	if clock.IsZero() {
		t.Error("the relay's clock was never set")
	}
}

func TestGenericDataIsReadAndWritten(t *testing.T) {
	r := startRelay(t)
	c := dial(t, r, nil)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "generic/1/1", pb.WireType_UINT32), item(2, "generic/1/2", pb.WireType_FLOAT32),
		item(3, "generic/1/2", pb.WireType_STRING, `{"kod":"description"}`), item(4, "generic/1/9", pb.WireType_UINT32)})
	if err != nil {
		t.Fatal(err)
	}
	if vals[0].GetU() != 1000 || vals[1].GetD() != 1.5 || vals[2].GetS() != "PICKUP I>" || vals[3].GetQuality() != drv.QualityBad {
		t.Fatalf("generic: %v %v %v %v", vals[0], vals[1], vals[2], vals[3])
	}
	if v, _ := c.Read(context.Background(), []*pb.Item{item(5, "generic/1/2", pb.WireType_JSON, `{"kod":"directory"}`)}); !strings.Contains(v[0].GetJson(), `"value":"PICKUP I`) ||
		!strings.Contains(v[0].GetJson(), `"value":1.5`) {
		t.Fatalf("directory: %s", v[0].GetJson())
	}
	if w := write(c, item(2, "generic/1/2", pb.WireType_FLOAT32), 2.25); !w.GetOk() {
		t.Fatalf("generic write: %s", w.GetError())
	}
	if v, _ := c.Read(context.Background(), []*pb.Item{item(2, "generic/1/2", pb.WireType_FLOAT32)}); v[0].GetD() != 2.25 {
		t.Fatalf("written back: %v", v[0])
	}
	if w := write(c, item(1, "generic/1/1", pb.WireType_UINT32), 5); w.GetOk() {
		t.Fatal("a read-only entry was written")
	}
}

func TestRecordedDisturbancesAreListedAndTransferred(t *testing.T) {
	r := startRelay(t)
	c := dial(t, r, nil)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "160/disturbances", pb.WireType_JSON), item(2, "160/disturbance/7", pb.WireType_JSON)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(vals[0].GetJson(), `"fault":7`) || !strings.Contains(vals[0].GetJson(), `"trip":true`) {
		t.Errorf("list: %s", vals[0].GetJson())
	}
	var rec struct {
		Fault    int  `json:"fault"`
		Complete bool `json:"complete"`
		Tags     []any
		Channels []struct {
			Channel int   `json:"channel"`
			Values  []int `json:"values"`
		}
	}
	if err := json.Unmarshal([]byte(vals[1].GetJson()), &rec); err != nil || rec.Fault != 7 || !rec.Complete || len(rec.Tags) != 2 ||
		len(rec.Channels) != 2 || len(rec.Channels[1].Values) != 40 || rec.Channels[1].Values[39] != 3900 {
		t.Fatalf("record: %v %+v", err, rec)
	}
}

func TestBrowseListsPointsAndGenericEntries(t *testing.T) {
	r := startRelay(t)
	c := dial(t, r, nil)
	var got []string
	b := c.(drv.Browser)
	collect := func(from string) {
		_ = b.Browse(context.Background(), &pb.BrowseRequest{From: from}, func(n *pb.BrowseNode) error { got = append(got, n.GetAddress()+"="+n.GetName()); return nil })
	}
	collect("")
	collect("generic")
	collect("generic/1")
	all := strings.Join(got, "\n")
	for _, want := range []string{"160/16=", "160/disturbances=", "generic/1=Group 1: SETTINGS", "generic/1/2=PICKUP I> (1/2)"} {
		if !strings.Contains(all, want) {
			t.Errorf("browse lacks %q:\n%s", want, all)
		}
	}
}

// A CP32Time2a is a time of day: it lands on today, yesterday when it is more than an hour ahead of now, tomorrow when
// now has just passed midnight and it is just after; a full date and an invalid time are taken as they are.
func TestTimeTagsTakeTheirDateFromNow(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	ofDay := func(h, m int) cp.Timestamp { return cp.Timestamp{Time: time.Date(1, 1, 1, h, m, 5, 250e6, time.UTC)} }
	for _, c := range []struct {
		tag  cp.Timestamp
		now  time.Time
		want time.Time
	}{
		{ofDay(9, 59), now, time.Date(2026, 12, 9, 9, 59, 5, 250e6, time.UTC)},
		{ofDay(10, 30), now, time.Date(2026, 12, 9, 10, 30, 5, 250e6, time.UTC)},
		{ofDay(23, 50), now, time.Date(2026, 12, 8, 23, 50, 5, 250e6, time.UTC)},
		{ofDay(0, 10), time.Date(2026, 12, 9, 23, 55, 0, 0, time.UTC), time.Date(2026, 12, 10, 0, 10, 5, 250e6, time.UTC)},
		{cp.Timestamp{Time: time.Date(2026, 10, 9, 15, 30, 0, 0, time.UTC)}, now, time.Date(2026, 10, 9, 15, 30, 0, 0, time.UTC)},
		{cp.Timestamp{Time: time.Date(1, 1, 1, 9, 0, 0, 0, time.UTC), Invalid: true}, now, now},
	} {
		if got := stamp(c.tag, c.now.UnixMilli()); got != c.want.UnixMilli() {
			t.Errorf("%v at %v: %v, want %v", c.tag.Time, c.now, time.UnixMilli(got).UTC(), c.want)
		}
	}
}
