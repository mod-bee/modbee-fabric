// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/goose"
	"github.com/otfabric/go-iec61850/rsession"
	"github.com/otfabric/go-mms"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// fakeCore is gateway-core as the server sees it: every write recorded (refused for the tags in refuse), and a
// history of samples.
type fakeCore struct {
	mu      sync.Mutex
	writes  []write
	refuse  map[string]string
	history []Sample
	taking  func() // called in each write core takes, before it answers
}

type write struct {
	tag    string
	v      any
	client string
}

func (f *fakeCore) Write(_ context.Context, tagID string, v any, client string) (northbound.Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if msg, ok := f.refuse[tagID]; ok {
		return northbound.Value{}, errors.New(msg)
	}
	f.writes = append(f.writes, write{tagID, v, client})
	if f.taking != nil {
		f.taking()
	}
	return northbound.Value{ID: tagID, V: v, Q: 192}, nil
}

func (f *fakeCore) History(_ context.Context, ids []string, _ time.Time, _ int) ([]Sample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.history, nil
}

func (f *fakeCore) taken() []write {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.writes
	f.writes = nil
	return out
}

const (
	ld  = "InteropIEDInteropLD"
	pld = "InteropIEDProt"
)

// interopMap is a map that makes the model of otfabric's interop fixture (the names its clients read), and a
// protection device with two setting groups.
func interopMap() Config {
	pt := func(id, ldi, ln, do, cdc, dt string) Point {
		return Point{TagID: id, Path: "Bay/" + id, DataType: dt, LD: ldi, LN: ln, DO: do, CDC: cdc}
	}
	ctl := func(p Point, m string) Point { p.CtlModel = m; return p }
	return Config{
		Version: 1, Source: "map", IEDName: "InteropIED",
		LDs: []LD{{Inst: "InteropLD", Desc: "Bay"}, {Inst: "Prot", SettingGroups: 2}},
		Points: []Point{
			pt("sps", "InteropLD", "GGIO1", "SPS1", "SPS", "bool"),
			pt("dps", "InteropLD", "GGIO1", "DPS1", "DPS", "int"),
			pt("totw", "InteropLD", "MMXU1", "TotW", "MV", "float"),
			pt("vah", "InteropLD", "MMTR1", "TotVAh", "BCR", "int"),
			ctl(pt("c1", "InteropLD", "GGIO1", "SPCSO1", "SPC", "bool"), "direct-normal"),
			ctl(pt("c2", "InteropLD", "GGIO1", "SPCSO2", "SPC", "bool"), "sbo-normal"),
			ctl(pt("c3", "InteropLD", "GGIO1", "SPCSO3", "SPC", "bool"), "sbo-enhanced"),
			ctl(pt("sp", "InteropLD", "GGIO1", "APCSO1", "APC", "float"), "direct-normal"),
			pt("set", "InteropLD", "GGIO1", "SetInt1", "ING", "int"),
			pt("str", "Prot", "PTOC1", "StrVal", "ASG", "float"),
		},
		DataSets: []DataSet{
			{LD: "InteropLD", Name: "dsInterop", Members: []string{"GGIO1.SPS1.stVal", "LLN0.Mod.stVal"}, Reports: "both", Log: true,
				GOOSE: &GoCB{AppID: 0x1001, MAC: "01-0C-CD-01-00-01", MinTimeMs: 10, MaxTimeMs: 1000}},
		},
		GOOSE:          Bus{Transport: "ethernet", Interface: "test0"},
		JournalEntries: 100, HistoryHours: 24,
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// serve starts a server for cfg on a free port with core, and a client of it.
func serve(t *testing.T, core Core, cfg Config) (*Server, *iec.Client) {
	t.Helper()
	port := freePort(t)
	s := New(core, t.TempDir(), port, "1.2.3", t.Logf)
	if err := s.SetConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := iec.Dial(ctx, "127.0.0.1:"+strconv.Itoa(port), iec.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return s, c
}

func ref(t *testing.T, s string) iec.Ref {
	t.Helper()
	r, err := iec.ParseRef(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s: not within 5 s", what)
}

// hub replaces the Ethernet interface with a hub the test listens on.
func hub(t *testing.T) *goose.Hub {
	t.Helper()
	h := goose.NewHub()
	old := openGOOSE
	openGOOSE = func(string, goose.TransportOptions) (goose.Transport, error) {
		return h.NewPort(goose.MAC{2, 0, 0, 0, 0, 1}), nil
	}
	t.Cleanup(func() { openGOOSE = old })
	return h
}

func TestTheMapsModelServesValuesWithQualityAndTime(t *testing.T) {
	hub(t)
	s, c := serve(t, &fakeCore{}, interopMap())
	at := time.UnixMilli(1_700_000_000_123)
	s.SetValues([]northbound.Value{
		{ID: "sps", V: true, Q: 192, T: at.UnixMilli()}, {ID: "dps", V: int64(2), Q: 192}, {ID: "totw", V: 12.5, Q: 192},
		{ID: "vah", V: int64(42), Q: drv.QualityNotConnected}, {ID: "c1", V: false, Q: 192},
	})
	ctx := context.Background()
	read := func(r string) *mms.Value {
		t.Helper()
		v, err := c.ReadRaw(ctx, ref(t, r))
		if err != nil {
			t.Fatalf("%s: %v", r, err)
		}
		return v
	}
	if b, _ := read(ld + "/GGIO1.SPS1.stVal[ST]").Bool(); !b {
		t.Error("SPS1.stVal is not the tag's true")
	}
	if ts, err := iec.DecodeTimestamp(read(ld + "/GGIO1.SPS1.t[ST]")); err != nil || ts.Time.Sub(at).Abs() > time.Microsecond {
		t.Errorf("SPS1.t = %v %v, want the tag's time", ts.Time, err)
	}
	if bits, _ := read(ld + "/GGIO1.DPS1.stVal[ST]").BitString(); len(bits) != 1 || bits[0]>>6 != 2 {
		t.Errorf("DPS1.stVal = %v, want on (10)", bits)
	}
	if f, _ := read(ld + "/MMXU1.TotW.mag.f[MX]").Float64(); f != 12.5 {
		t.Errorf("TotW.mag.f = %v", f)
	}
	if q, _ := iec.DecodeQuality(read(ld + "/MMTR1.TotVAh.q[ST]")); q.Validity() != iec.ValidityInvalid || q&iec.QualityFailure == 0 {
		t.Errorf("a tag not connected is q %v, want invalid with failure", q)
	}
	if q, _ := iec.DecodeQuality(read(ld + "/GGIO1.SPS1.q[ST]")); !q.IsGood() {
		t.Errorf("a good tag is q %v", q)
	}
	if d, _ := read(ld + "/GGIO1.SPS1.d[DC]").VisibleString(); d != "Bay/sps" {
		t.Errorf("SPS1.d = %q, want the tag's path", d)
	}
	if p, _ := read("InteropIEDProt/LPHD1.Proxy.stVal[ST]").Bool(); !p {
		t.Error("LPHD1.Proxy is not true: the gateway is a proxy")
	}
	s.SetStale()
	if q, _ := iec.DecodeQuality(read(ld + "/GGIO1.SPS1.q[ST]")); q.Validity() != iec.ValidityQuestionable || q&iec.QualityOldData == 0 {
		t.Errorf("with core's values gone q = %v, want questionable, old data", q)
	}
}

func TestWritesAndControlsGoThroughCoresWritePath(t *testing.T) {
	hub(t)
	core := &fakeCore{refuse: map[string]string{}}
	_, c := serve(t, core, interopMap())
	ctx := context.Background()

	if err := c.Write(ctx, ref(t, ld+"/GGIO1.SetInt1.setVal[SP]"), mms.NewInteger(7)); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || w[0].tag != "set" || w[0].v != int64(7) {
		t.Fatalf("a setting's write reached core as %+v", w)
	}
	core.refuse["set"] = "Out of the tag's write range."
	if err := c.Write(ctx, ref(t, ld+"/GGIO1.SetInt1.setVal[SP]"), mms.NewInteger(70000)); err == nil {
		t.Error("a write core refused was taken")
	}
	if err := c.Write(ctx, ref(t, ld+"/GGIO1.SPS1.stVal[ST]"), mms.NewBoolean(false)); err == nil {
		t.Error("a status was written")
	}
	if w := core.taken(); len(w) != 0 {
		t.Fatalf("refused writes reached core: %+v", w)
	}

	if err := c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO1"), iec.OperateParams{CtlVal: mms.NewBoolean(true), CtlNum: 1}); err != nil {
		t.Fatalf("direct operate: %v", err)
	}
	if _, err := c.Select(ctx, ref(t, ld+"/GGIO1.SPCSO2")); err != nil {
		t.Fatalf("select: %v", err)
	}
	if err := c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO2"), iec.OperateParams{CtlVal: mms.NewBoolean(true), CtlNum: 2}); err != nil {
		t.Fatalf("operate after select: %v", err)
	}
	p := iec.OperateParams{CtlVal: mms.NewBoolean(false), CtlNum: 3}
	if err := c.SelectWithValue(ctx, ref(t, ld+"/GGIO1.SPCSO3"), p); err != nil {
		t.Fatalf("select with value: %v", err)
	}
	if term, err := c.OperateWait(ctx, ref(t, ld+"/GGIO1.SPCSO3"), p); err != nil || term == nil {
		t.Fatalf("enhanced operate: %v %v", term, err)
	}
	if err := c.Operate(ctx, ref(t, ld+"/GGIO1.APCSO1"), iec.OperateParams{CtlVal: mms.NewStructure([]*mms.Value{mms.NewFloat32(21.5)}), CtlNum: 4}); err != nil {
		t.Fatalf("analogue operate: %v", err)
	}
	w := core.taken()
	if len(w) != 4 || w[0].tag != "c1" || w[0].v != true || w[1].tag != "c2" || w[2].tag != "c3" || w[2].v != false || w[3].tag != "sp" || w[3].v != 21.5 {
		t.Fatalf("controls reached core as %+v", w)
	}
	core.refuse["c1"] = "The device is not connected."
	if err := c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO1"), iec.OperateParams{CtlVal: mms.NewBoolean(false), CtlNum: 5}); err == nil {
		t.Error("a control core refused was taken")
	}
}

// An operate's status takes core's read-back before the operate's response: a client that reads stVal right after
// the operate (libiec61850's ied-controller: select, operate, read stVal) reads the new value. Core holds the server's
// lock for 200 ms as it answers, so a read-back taken after the response would leave the old value for that read.
func TestAnOperatesStatusIsSetBeforeItsResponse(t *testing.T) {
	hub(t)
	core := &fakeCore{}
	s, c := serve(t, core, interopMap())
	s.SetValues([]northbound.Value{{ID: "c1", V: false, Q: 192}})
	core.mu.Lock()
	core.taking = func() {
		held := make(chan struct{})
		go func() {
			s.mu.Lock()
			close(held)
			time.Sleep(200 * time.Millisecond)
			s.mu.Unlock()
		}()
		<-held
	}
	core.mu.Unlock()
	ctx := context.Background()
	for i, on := range []bool{true, false, true} {
		if err := c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO1"), iec.OperateParams{CtlVal: mms.NewBoolean(on), CtlNum: uint8(i + 1)}); err != nil {
			t.Fatalf("operate %v: %v", on, err)
		}
		v, err := c.ReadRaw(ctx, ref(t, ld+"/GGIO1.SPCSO1.stVal[ST]"))
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := v.Bool(); b != on {
			t.Fatalf("stVal read right after operating %v is %v", on, b)
		}
	}
}

func TestSettingGroupsWriteTheActiveGroupsValues(t *testing.T) {
	hub(t)
	core := &fakeCore{}
	s, c := serve(t, core, interopMap())
	s.SetValues([]northbound.Value{{ID: "str", V: 100.0, Q: 192}})
	ctx := context.Background()
	str := ref(t, pld+"/PTOC1.StrVal.setMag.f[SE]")
	// Group 2 is edited to 150, then made active: the tag gets 150.
	if err := c.SelectEditSG(ctx, pld, 2); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEditSGValue(ctx, str, mms.NewFloat32(150)); err != nil {
		t.Fatal(err)
	}
	if err := c.ConfirmEditSG(ctx, pld); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 0 {
		t.Fatalf("an edit of a group not active wrote %+v", w)
	}
	if err := c.SelectActiveSG(ctx, pld, 2); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || w[0].tag != "str" || w[0].v != 150.0 {
		t.Fatalf("activating group 2 wrote %+v", w)
	}
	if err := c.SelectActiveSG(ctx, pld, 1); err != nil {
		t.Fatal(err)
	}
	if w := core.taken(); len(w) != 1 || w[0].v != 100.0 {
		t.Fatalf("activating group 1 wrote %+v", w)
	}
	// The groups are kept in the server's folder.
	raw, err := os.ReadFile(filepath.Join(s.dir, "setting-groups.json"))
	if err != nil || !bytes.Contains(raw, []byte("150")) {
		t.Errorf("setting groups kept: %s %v", raw, err)
	}
}

func TestLogsStartFromTheHistoryAndTheCIDIsServed(t *testing.T) {
	hub(t)
	at := time.Now().Add(-time.Hour).UTC()
	core := &fakeCore{history: []Sample{{TagID: "sps", Time: at.Format(time.RFC3339Nano), Value: true, Quality: 192}}}
	s, c := serve(t, core, interopMap())
	ctx := context.Background()
	entries, err := c.ReadJournalAll(ctx, ld, "LLN0$GeneralLog", at.Add(-time.Minute), time.Now().Add(time.Minute))
	if err != nil || len(entries) == 0 {
		t.Fatalf("the log holds %d entries (%v), want the history's", len(entries), err)
	}
	data, _, err := c.ReadFile(ctx, "InteropIED.cid")
	if err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(filepath.Join(s.dir, "gateway.cid"))
	if err != nil || !bytes.Equal(data, onDisk) || !bytes.Contains(data, []byte(`<GSEControl name="gcb01"`)) {
		t.Errorf("the CID served and written differ, or lack the GOOSE control block (%v)", err)
	}
	if st := s.Status(); st.IED != "InteropIED" || st.CIDFile != "InteropIED.cid" || st.Points != 10 || len(st.GOOSE) != 1 {
		t.Errorf("status %+v", st)
	}
}

// TestAFileModelBindsByItsTypes: the CID the gateway made, loaded as a file, binds the same points without classes.
func TestAFileModelBindsByItsTypes(t *testing.T) {
	cfg := interopMap()
	text, err := generate(cfg, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	file := Config{Version: 2, Source: "file", SCL: text}
	for _, p := range cfg.Points {
		p.CDC, p.CtlModel = "", ""
		file.Points = append(file.Points, p)
	}
	core := &fakeCore{}
	s, c := serve(t, core, file)
	s.SetValues([]northbound.Value{{ID: "totw", V: 3.25, Q: 192}})
	ctx := context.Background()
	if v, err := c.ReadRaw(ctx, ref(t, ld+"/MMXU1.TotW.mag.f[MX]")); err != nil {
		t.Fatal(err)
	} else if f, _ := v.Float64(); f != 3.25 {
		t.Errorf("TotW = %v", f)
	}
	// The file's control model (sbo-with-enhanced-security) is the one served.
	p := iec.OperateParams{CtlVal: mms.NewBoolean(true), CtlNum: 1}
	if err := c.Operate(ctx, ref(t, ld+"/GGIO1.SPCSO3"), p); err == nil {
		t.Error("an SBO control operated without a select")
	}
	bad := file
	bad.Points = append(bad.Points, Point{TagID: "x", Path: "Bay/x", LD: "InteropLD", LN: "GGIO1", DO: "Nope"})
	if err := s.SetConfig(ctx, bad); err == nil {
		t.Error("a point the file does not have was taken")
	}
}

func TestGOOSEIsPublishedOnAChangeOfItsDataSet(t *testing.T) {
	h := hub(t)
	sub, err := goose.NewSubscriber(h.NewPort(goose.MAC{2, 0, 0, 0, 0, 2}), goose.SubscriberConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sub.Run(ctx) }()
	subn, err := sub.Subscribe(goose.SubscriptionConfig{GocbRef: ld + "/LLN0$GO$gcb01", OnlyStateChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := serve(t, &fakeCore{}, interopMap())
	s.SetValues([]northbound.Value{{ID: "sps", V: true, Q: 192}})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-subn.Events():
			if e.Frame != nil && len(e.Frame.PDU.AllData) > 0 {
				if b, _ := e.Frame.PDU.AllData[0].Bool(); b {
					return
				}
			}
		case <-deadline:
			t.Fatal("no GOOSE state with SPS1 true within 5 s")
		}
	}
}

func TestRGOOSEIsSignedOverUDP(t *testing.T) {
	key := []byte("modbee-rig-goose")
	keys, err := rsession.NewKeyRing(rsession.Key{ID: 1, Material: key, MAC: rsession.MACHMACSHA256_128})
	if err != nil {
		t.Fatal(err)
	}
	rx, err := rsession.Open(rsession.Config{SI: rsession.SIGOOSE, LocalAddr: netipLoopback(t), Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer rx.Close()
	cfg := interopMap()
	cfg.GOOSE = Bus{Transport: "udp", Remote: rx.LocalAddr().String(), KeyID: 1, Key: "6d6f646265652d7269672d676f6f7365", MAC: "hmac-sha256-128"}
	s, _ := serve(t, &fakeCore{}, cfg)
	s.SetValues([]northbound.Value{{ID: "sps", V: true, Q: 192}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	frame, err := rx.Recv(ctx)
	if err != nil || len(frame) == 0 {
		t.Fatalf("no signed R-GOOSE frame: %v", err)
	}
}

func netipLoopback(t *testing.T) netip.AddrPort {
	t.Helper()
	return netip.MustParseAddrPort("127.0.0.1:" + strconv.Itoa(freeUDPPort(t)))
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// TestAClientControlsTheGoCBOverMMS: a client reads the GOOSE control block and disables it; no state is sent then.
func TestAClientControlsTheGoCBOverMMS(t *testing.T) {
	h := hub(t)
	sub, err := goose.NewSubscriber(h.NewPort(goose.MAC{2, 0, 0, 0, 0, 3}), goose.SubscriberConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sub.Run(ctx) }()
	subn, err := sub.Subscribe(goose.SubscriptionConfig{GocbRef: ld + "/LLN0$GO$gcb01", OnlyStateChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	s, c := serve(t, &fakeCore{}, interopMap())
	cb, err := c.GetGoCB(ctx, ld, "LLN0$GO$gcb01")
	if err != nil || !cb.GoEna || cb.DstAddress.AppID != 0x1001 || cb.DatSet != ld+"/LLN0$dsInterop" {
		t.Fatalf("GoCB %+v %v", cb, err)
	}
	off := false
	if err := c.SetGoCB(ctx, ld, "LLN0$GO$gcb01", iec.GoCBUpdate{GoEna: &off}); err != nil {
		t.Fatal(err)
	}
	for len(subn.Events()) > 0 {
		<-subn.Events()
	}
	s.SetValues([]northbound.Value{{ID: "sps", V: true, Q: 192}})
	select {
	case e := <-subn.Events():
		if e.Frame != nil {
			t.Fatalf("a disabled GoCB sent state %d", e.Frame.PDU.StNum)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

// A data object's value, quality and time change together: the GOOSE state and the report the change makes carry the
// new value with its q and t (not the value first and its q and t in later ones), and a change of the quality alone
// is published and reported too.
func TestAChangeGoesWithItsQualityAndTime(t *testing.T) {
	h := hub(t)
	gsub, err := goose.NewSubscriber(h.NewPort(goose.MAC{2, 0, 0, 0, 0, 2}), goose.SubscriberConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = gsub.Run(ctx) }()
	states, err := gsub.Subscribe(goose.SubscriptionConfig{GocbRef: ld + "/LLN0$GO$gcb01", OnlyStateChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg := interopMap()
	cfg.DataSets = []DataSet{{LD: "InteropLD", Name: "dsSps", Members: []string{"GGIO1.SPS1"}, Reports: "unbuffered",
		GOOSE: &GoCB{AppID: 0x1002, MAC: "01-0C-CD-01-00-02", MinTimeMs: 10, MaxTimeMs: 1000}}}
	s, c := serve(t, &fakeCore{}, cfg)
	var rcb string
	names, err := c.ListReports(ctx, ld)
	for _, n := range names {
		if strings.Contains(n, "urcb01") {
			rcb = n
		}
	}
	if rcb == "" {
		t.Fatalf("no urcb01 in %v (%v)", names, err)
	}
	info, err := c.GetReportControlBlock(ctx, ld, rcb)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := c.SubscribeReport(ctx, info.RptID, iec.SubscribeReportOptions{QueueSize: 64, AutoEnable: true, LD: ld, RCBItemID: rcb})
	if err != nil {
		t.Fatal(err)
	}
	defer reports.Close()

	// SPS1 as a whole (FC ST): stVal, q, t
	type sps struct {
		stVal bool
		q     iec.Quality
		t     time.Time
	}
	decode := func(v *mms.Value) (sps, bool) {
		m, ok := v.Structure()
		if !ok || len(m) < 3 {
			return sps{}, false
		}
		var out sps
		out.stVal, _ = m[0].Bool()
		out.q, _ = iec.DecodeQuality(m[1])
		ts, err := iec.DecodeTimestamp(m[2])
		out.t = ts.Time
		return out, err == nil
	}
	published := func(what string, ok func(sps) bool) sps {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case e := <-states.Events():
				if e.Frame == nil || len(e.Frame.PDU.AllData) == 0 {
					continue
				}
				if v, good := decode(e.Frame.PDU.AllData[0]); good && ok(v) {
					return v
				}
			case <-deadline:
				t.Fatalf("GOOSE: no state %s within 5 s", what)
			}
		}
	}
	reported := func(what string, ok func(sps) bool) sps {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case r := <-reports.Reports():
				for _, v := range r.Values {
					if x, good := decode(v.MMS()); good && ok(x) {
						return x
					}
				}
			case <-deadline:
				t.Fatalf("report: none %s within 5 s", what)
			}
		}
	}
	at := time.UnixMilli(1_700_000_000_123)
	same := func(a time.Time) bool { return a.Sub(at).Abs() < time.Millisecond }
	s.SetValues([]northbound.Value{{ID: "sps", V: true, Q: 192, T: at.UnixMilli()}})
	if v := published("with stVal true", func(v sps) bool { return v.stVal }); !same(v.t) || !v.q.IsGood() {
		t.Errorf("GOOSE: the first state with stVal true has t %v q %v, want t %v, good", v.t, v.q, at)
	}
	if v := reported("with stVal true", func(v sps) bool { return v.stVal }); !same(v.t) || !v.q.IsGood() {
		t.Errorf("report: the first with stVal true has t %v q %v, want t %v, good", v.t, v.q, at)
	}
	// the quality alone
	s.SetValues([]northbound.Value{{ID: "sps", V: true, Q: drv.QualityNotConnected, T: at.UnixMilli()}})
	invalid := func(v sps) bool { return v.stVal && v.q.Validity() == iec.ValidityInvalid }
	published("with q invalid", invalid)
	reported("with q invalid", invalid)
}
