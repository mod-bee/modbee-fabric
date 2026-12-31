// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/scl"
	"github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// demo.icd is go-iec61850's demo IED (MIT): LD1 with a measurement, a direct control, unbuffered reports, a log, two
// setting groups, a GOOSE control block and a 9-2LE Sampled Values control block.
//
//go:embed testdata/demo.icd
var demoICD []byte

const domain = "DemoIEDLD1"

// files is a server's file store for the tests.
type files map[string][]byte

func (f files) List(_ context.Context, req mms.FileListRequest) (*mms.FileListResult, error) {
	out := &mms.FileListResult{}
	for name, b := range f {
		out.Entries = append(out.Entries, mms.FileEntry{Name: name, Size: int64(len(b))})
	}
	return out, nil
}

func (f files) Open(_ context.Context, path string) (mms.FileHandle, mms.FileAttributes, error) {
	b, ok := f[path]
	if !ok {
		return nil, mms.FileAttributes{}, fs.ErrNotExist
	}
	return &fileHandle{data: b}, mms.FileAttributes{Size: int64(len(b))}, nil
}

type fileHandle struct{ data []byte }

func (f files) Read(_ context.Context, h mms.FileHandle, maxBytes int) ([]byte, bool, error) {
	fh := h.(*fileHandle)
	n := min(maxBytes, len(fh.data))
	chunk := fh.data[:n]
	fh.data = fh.data[n:]
	return chunk, len(fh.data) > 0, nil
}
func (f files) Close(context.Context, mms.FileHandle) error { return nil }
func (f files) Delete(_ context.Context, name string) error {
	delete(f, name)
	return nil
}
func (f files) Rename(_ context.Context, from, to string) error {
	f[to] = f[from]
	delete(f, from)
	return nil
}
func (f files) ObtainFile(context.Context, string, string) error { return errors.New("not offered") }

// demoServer serves demo.icd on loopback, its SPCSO1 operated as the model given (its handler sets stVal).
func demoServer(t *testing.T, model iec.CtlModel) (*iec.Server, string, *[]iec.ControlRequest) {
	t.Helper()
	return controlServer(t, model, iec.ControlHandler{})
}

// controlServer is demoServer with a handler for SPCSO1; without an OnOperate of its own it sets stVal.
func controlServer(t *testing.T, model iec.CtlModel, h iec.ControlHandler) (*iec.Server, string, *[]iec.ControlRequest) {
	t.Helper()
	// LLN0 with the local/remote key of its device (Loc), which the demo leaves out.
	icd := bytes.Replace(demoICD, []byte(`<DO name="Beh" type="INS_T"/>`), []byte(`<DO name="Beh" type="INS_T"/><DO name="Loc" type="SPS_T"/>`), 1)
	doc, err := scl.Parse(bytes.NewReader(icd))
	if err != nil {
		t.Fatal(err)
	}
	m, err := iec.NewServerModelFromSCL(doc, "DemoIED", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := iec.ServerOptions{FileProvider: files{"demo.icd": demoICD, "rec.cfg": []byte("station\n")}, Identity: &iec.ServerIdentity{Vendor: "ModBee", Model: "demo", Revision: "1"}}
	opts.MMS.JournalProvider = iec.NewMemoryJournalProvider()
	srv, err := iec.NewServer(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv.ValueStore().Set(domain+"/MMXU1$MX$PhV$phsA$cVal$mag$f", mms.NewFloat(0))
	srv.ValueStore().Set(domain+"/GGIO1$CF$SPCSO1$ctlModel", mms.NewInteger(int64(model)))
	srv.EnableReports()
	srv.EnableJournals()
	srv.EnableSettingGroups(iec.SettingGroupHandler{})
	var mu sync.Mutex
	got := &[]iec.ControlRequest{}
	if h.OnOperate == nil {
		h.OnOperate = func(ctx context.Context, req iec.ControlRequest) error {
			mu.Lock()
			*got = append(*got, req)
			mu.Unlock()
			on, _ := req.CtlVal.Bool()
			srv.SetValue(ctx, domain+"/GGIO1$ST$SPCSO1$stVal", mms.NewBoolean(on))
			return nil
		}
	}
	if err = srv.RegisterControl(domain, "GGIO1.SPCSO1", model, h); err != nil {
		t.Fatal(err)
	}
	ln, err := iso.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.ListenAndServe(ctx, ln); err != nil && ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		srv.Close()
		<-done
	})
	return srv, ln.Addr().String(), got
}

func dial(t *testing.T, addr string, extra map[string]any) *conn {
	t.Helper()
	host, port, _ := net.SplitHostPort(addr)
	cfg := map[string]any{"host": host, "port": json.Number(port), "timeoutMs": 3000}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func item(id uint32, addr string, w pb.WireType, opts string) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, Count: 1, OptionsJson: opts}
}

func read(t *testing.T, c drv.Conn, it *pb.Item) *pb.Value {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	vals, err := c.Read(ctx, []*pb.Item{it})
	if err != nil {
		t.Fatal(err)
	}
	return vals[0]
}

func write(t *testing.T, c drv.Conn, it *pb.Item, v any) *pb.WriteStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := c.Write(ctx, []*pb.WriteItem{{Item: it, Value: drv.ToValue(it.GetItemId(), v, 0)}})
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

// A measurement reads with the quality and time of its data object: good, then invalid as the server says.
func TestReadTakesTheDataObjectsQualityAndTime(t *testing.T) {
	srv, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	ctx := context.Background()
	srv.SetValue(ctx, domain+"/MMXU1$MX$PhV$phsA$cVal$mag$f", mms.NewFloat(230.5))
	srv.SetValue(ctx, domain+"/MMXU1$MX$PhV$phsA$t", iec.EncodeTimestamp(iec.Timestamp{Time: at}))
	it := item(1, domain+"/MMXU1.PhV.phsA.cVal.mag.f[MX]", pb.WireType_FLOAT32, "")
	v := read(t, c, it)
	if v.GetD() != 230.5 || v.GetQuality() != drv.QualityGood || v.GetSourceTsMs() != at.UnixMilli() {
		t.Fatalf("read %v (quality %d, time %d), want 230.5 good at %d", v.GetD(), v.GetQuality(), v.GetSourceTsMs(), at.UnixMilli())
	}
	srv.SetValue(ctx, domain+"/MMXU1$MX$PhV$phsA$q", iec.EncodeQuality(iec.Quality(0).WithValidity(iec.ValidityInvalid)))
	if v := read(t, c, it); v.GetQuality() != drv.QualityBad {
		t.Fatalf("an invalid value read with quality %d, want bad", v.GetQuality())
	}
	whole := read(t, c, item(2, domain+"/MMXU1.PhV.phsA[MX]", pb.WireType_JSON, ""))
	if !strings.Contains(whole.GetJson(), `"validity":"invalid"`) || !strings.Contains(whole.GetJson(), `230.5`) {
		t.Fatalf("the data object read as %s", whole.GetJson())
	}
}

// A direct control is operated with the originator given and reads its status.
func TestDirectControl(t *testing.T) {
	_, addr, got := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, map[string]any{"orCat": "station-control"})
	it := item(1, domain+"/GGIO1.SPCSO1[CO]", pb.WireType_BOOL, `{"orIdent":"op1","controlTest":"yes"}`)
	if st := write(t, c, it, true); !st.GetOk() {
		t.Fatalf("operate: %s", st.GetError())
	}
	if v := read(t, c, it); !v.GetB() {
		t.Fatalf("the control's status read %v after operating it on", v)
	}
	if len(*got) != 1 || (*got)[0].Origin.OrCat != iec.OrCatStationControl || string((*got)[0].Origin.OrIdent) != "op1" || !(*got)[0].Test {
		t.Fatalf("the server received %+v", *got)
	}
}

// A control with enhanced security is selected with its value, operated, and its termination awaited.
func TestSelectBeforeOperateEnhanced(t *testing.T) {
	_, addr, got := demoServer(t, iec.CtlModelSBOEnhanced)
	c := dial(t, addr, nil)
	it := item(1, domain+"/GGIO1.SPCSO1[CO]", pb.WireType_BOOL, "")
	if st := write(t, c, it, true); !st.GetOk() {
		t.Fatalf("operate: %s", st.GetError())
	}
	if v := read(t, c, it); !v.GetB() || len(*got) != 1 {
		t.Fatalf("status %v, operates %d", v, len(*got))
	}
}

// A subscription is reported by the report control block whose data set holds the points: the interrogation's values
// at once, then each change.
func TestReportsCarryTheirDataSet(t *testing.T) {
	srv, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	items := []*pb.Item{
		item(1, domain+"/MMXU1.PhV.phsA.cVal.mag.f[MX]", pb.WireType_FLOAT64, ""),
		item(2, domain+"/GGIO1.SPCSO1.stVal[ST]", pb.WireType_BOOL, ""),
		item(3, domain+"/LLN0.Mod.stVal[ST]", pb.WireType_INT32, ""), // in no data set: read at the period
	}
	var mu sync.Mutex
	last := map[uint32]*pb.Value{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := c.Subscribe(ctx, items, 60000, func(vals []*pb.Value) {
		mu.Lock()
		for _, v := range vals {
			last[v.GetItemId()] = v
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			mu.Lock()
			done := ok()
			mu.Unlock()
			if done {
				return
			}
		}
		t.Fatalf("%s: %v", what, last)
	}
	wait("the first values", func() bool { return last[1] != nil && last[2] != nil && last[3] != nil })
	c.reports.mu.Lock()
	enabled := len(c.reports.rcbs)
	c.reports.mu.Unlock()
	if enabled != 1 {
		t.Fatalf("%d report control blocks enabled, want 1", enabled)
	}
	srv.SetValue(context.Background(), domain+"/MMXU1$MX$PhV$phsA$cVal$mag$f", mms.NewFloat(231.25))
	wait("the reported change", func() bool { return last[1].GetD() == 231.25 })
}

// A block enabled for one Subscribe serves the next that plans on it after the first has ended (its context
// cancelled): its report subscription lives as long as the connection.
func TestABlockOutlivesTheSubscribeThatEnabledIt(t *testing.T) {
	srv, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	var mu sync.Mutex
	last := map[uint32]*pb.Value{}
	report := func(vals []*pb.Value) {
		mu.Lock()
		for _, v := range vals {
			last[v.GetItemId()] = v
		}
		mu.Unlock()
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			mu.Lock()
			done := ok()
			mu.Unlock()
			if done {
				return
			}
		}
		t.Fatalf("%s: %v", what, last)
	}
	first, cancelFirst := context.WithCancel(context.Background())
	stopFirst, err := c.Subscribe(first, []*pb.Item{item(1, domain+"/MMXU1.PhV.phsA.cVal.mag.f[MX]", pb.WireType_FLOAT64, "")}, 60000, report)
	if err != nil {
		t.Fatal(err)
	}
	wait("the first's value", func() bool { return last[1] != nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := c.Subscribe(ctx, []*pb.Item{item(2, domain+"/GGIO1.SPCSO1.stVal[ST]", pb.WireType_BOOL, "")}, 60000, report)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	wait("the second's value", func() bool { return last[2] != nil })
	stopFirst()
	cancelFirst()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	want := !last[2].GetB()
	mu.Unlock()
	srv.SetValue(context.Background(), domain+"/GGIO1$ST$SPCSO1$stVal", mms.NewBoolean(want))
	wait("the second's change reported after the first ended", func() bool { return last[2].GetB() == want })
}

// Browse walks the server's model down to an attribute with its type, and so does the SCL file's without a server.
func TestBrowseLiveAndFromSCL(t *testing.T) {
	_, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	walk := func(b func(*pb.BrowseRequest, func(*pb.BrowseNode) error) error, from string) map[string]*pb.BrowseNode {
		t.Helper()
		out := map[string]*pb.BrowseNode{}
		if err := b(&pb.BrowseRequest{From: from}, func(n *pb.BrowseNode) error { out[n.GetAddress()] = n; return nil }); err != nil {
			t.Fatalf("browse %q: %v", from, err)
		}
		return out
	}
	live := func(r *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
		return c.Browse(context.Background(), r, send)
	}
	cfg, _ := json.Marshal(map[string]any{"host": "192.0.2.1", "scl": string(demoICD)})
	offline := func(r *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
		handled, err := New().BrowseModel(context.Background(), string(cfg), r, send)
		if !handled {
			t.Fatal("a connection with an SCL file browses it")
		}
		return err
	}
	for name, b := range map[string]func(*pb.BrowseRequest, func(*pb.BrowseNode) error) error{"live": live, "scl": offline} {
		if top := walk(b, ""); top[domain] == nil {
			t.Fatalf("%s: no logical device %s in %v", name, domain, keys(top))
		}
		ld := walk(b, domain)
		for _, want := range []string{domain + "/MMXU1", "dataset:" + domain + "/LLN0.dsAll", "setting-group:" + domain} {
			if ld[want] == nil {
				t.Fatalf("%s: %s not under the logical device (%v)", name, want, keys(ld))
			}
		}
		do := walk(b, domain+"/GGIO1.SPCSO1")
		if n := do[domain+"/GGIO1.SPCSO1[ST]"]; n == nil || !n.GetHasChildren() || n.GetReadable() {
			t.Fatalf("%s: the status attributes are a folder to open, not one value to choose: %v", name, n)
		}
		st := walk(b, domain+"/GGIO1.SPCSO1[ST]")
		if n := st[domain+"/GGIO1.SPCSO1.stVal[ST]"]; n == nil || n.GetWireType() != pb.WireType_BOOL {
			t.Fatalf("%s: stVal is %v", name, n)
		}
		if n := st[domain+"/GGIO1.SPCSO1.t[ST]"]; n == nil || n.GetWireType() != pb.WireType_DATETIME {
			t.Fatalf("%s: t is %v", name, n)
		}
		if n := do[domain+"/GGIO1.SPCSO1[CO]"]; n == nil || !n.GetWritable() || n.GetWireType() != pb.WireType_BOOL {
			t.Fatalf("%s: the control is %v (%v)", name, n, keys(do))
		}
		mag := walk(b, domain+"/MMXU1.PhV.phsA.cVal.mag[MX]")
		if n := mag[domain+"/MMXU1.PhV.phsA.cVal.mag.f[MX]"]; n == nil || n.GetWireType() != pb.WireType_FLOAT32 {
			t.Fatalf("%s: mag.f is %v", name, n)
		}
	}
}

func keys(m map[string]*pb.BrowseNode) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Setting groups switch, files are listed and read, the server says who it is, the log holds the changes.
func TestSettingGroupsFilesIdentityAndLog(t *testing.T) {
	srv, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	c := dial(t, addr, nil)
	if st := write(t, c, item(1, "setting-group:"+domain+"/active", pb.WireType_UINT8, ""), 2); !st.GetOk() {
		t.Fatalf("select setting group 2: %s", st.GetError())
	}
	if v := read(t, c, item(2, domain+"/PTOC1.StrVal.setMag.f[SG]", pb.WireType_FLOAT64, "")); v.GetD() != 150 {
		t.Fatalf("setting group 2's StrVal read %v, want 150", v)
	}
	if v := read(t, c, item(3, "setting-group:"+domain+"/active", pb.WireType_UINT8, "")); v.GetU() != 2 {
		t.Fatalf("the active group read %v", v)
	}
	if v := read(t, c, item(4, "directory:", pb.WireType_JSON, "")); !strings.Contains(v.GetJson(), "demo.icd") {
		t.Fatalf("the directory read %s", v.GetJson())
	}
	if v := read(t, c, item(5, "file:rec.cfg", pb.WireType_STRING, "")); v.GetS() != "station\n" {
		t.Fatalf("the file read %q", v.GetS())
	}
	if st := write(t, c, item(6, "rename-file:rec.cfg", pb.WireType_STRING, ""), "old.cfg"); !st.GetOk() {
		t.Fatalf("rename: %s", st.GetError())
	}
	gone := item(7, "delete-file:old.cfg", pb.WireType_BOOL, "")
	if v := read(t, c, gone); v.GetB() || v.GetQuality() != drv.QualityGood {
		t.Fatalf("an existing file reads deleted: %v", v)
	}
	if st := write(t, c, gone, true); !st.GetOk() {
		t.Fatalf("delete: %s", st.GetError())
	}
	if v := read(t, c, gone); !v.GetB() {
		t.Fatalf("a deleted file reads %v", v)
	}
	if v := read(t, c, item(8, "server:identity", pb.WireType_JSON, "")); !strings.Contains(v.GetJson(), `"vendor":"ModBee"`) {
		t.Fatalf("identity read %s", v.GetJson())
	}
	srv.SetValue(context.Background(), domain+"/MMXU1$MX$PhV$phsA$cVal$mag$f", mms.NewFloat(42))
	var log *pb.Value
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if log = read(t, c, item(9, "journal:"+domain+"/LLN0$EventLog", pb.WireType_JSON, "")); strings.Contains(log.GetJson(), "42") {
			return
		}
	}
	t.Fatalf("the log read %s", log.GetJson())
}

// A data set reads as its members by reference.
func TestDataSet(t *testing.T) {
	srv, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	srv.SetValue(context.Background(), domain+"/MMXU1$MX$PhV$phsA$cVal$mag$f", mms.NewFloat(12.5))
	c := dial(t, addr, nil)
	v := read(t, c, item(1, "dataset:"+domain+"/LLN0.dsAll", pb.WireType_JSON, ""))
	if !strings.Contains(v.GetJson(), `"`+domain+`/MMXU1.PhV.phsA.cVal.mag.f[MX]":12.5`) {
		t.Fatalf("the data set read %s", v.GetJson())
	}
}

// Test says who the server is; a connection the network drops fails it.
func TestIdentityAndLoss(t *testing.T) {
	_, addr, _ := demoServer(t, iec.CtlModelDirectNormal)
	proxy, drop := relay(t, addr)
	c := dial(t, proxy, nil)
	id, err := c.Identity(context.Background())
	if err != nil || !strings.Contains(id, "ModBee demo 1") {
		t.Fatalf("identity %q, %v", id, err)
	}
	drop()
	select {
	case <-c.Failed():
	case <-time.After(10 * time.Second):
		t.Fatal("a dropped connection did not fail")
	}
}

// relay passes one TCP connection on to addr; drop cuts it.
func relay(t *testing.T, addr string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", addr)
			if err != nil {
				_ = a.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, a, b)
			mu.Unlock()
			go func() { _, _ = io.Copy(a, b) }()
			go func() { _, _ = io.Copy(b, a) }()
		}
	}()
	drop := func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}
	t.Cleanup(drop)
	return ln.Addr().String(), drop
}

// An SCD's IEDs are found as connections with their addresses.
func TestDiscoverFromSCL(t *testing.T) {
	cfg, _ := json.Marshal(map[string]any{"scl": string(demoICD)})
	var found []*pb.DiscoveredDevice
	err := New().Discover(context.Background(), &pb.DiscoverRequest{Type: "iec-61850", ConfigJson: string(cfg)}, func(d *pb.DiscoveredDevice) error {
		found = append(found, d)
		return nil
	})
	if err != nil || len(found) != 1 {
		t.Fatalf("found %v, %v", found, err)
	}
	var c Config
	if err := json.Unmarshal([]byte(found[0].GetConfigJson()), &c); err != nil || c.Host != "127.0.0.1" || c.SCLIED != "DemoIED" || c.SCLAccessPoint != "S1" {
		t.Fatalf("the IED's settings %s", found[0].GetConfigJson())
	}
}

func TestValidate(t *testing.T) {
	p := New()
	for _, tc := range []struct {
		addr string
		w    pb.WireType
		ok   bool
	}{
		{domain + "/MMXU1.TotW.mag.f[MX]", pb.WireType_FLOAT32, true},
		{domain + "/CSWI1.Pos[CO]", pb.WireType_BOOL, true},
		{"dataset:" + domain + "/LLN0.dsAll", pb.WireType_JSON, true},
		{"dataset:" + domain + "/LLN0.dsAll", pb.WireType_FLOAT32, false},
		{"file:COMTRADE/rec.cfg", pb.WireType_BYTES, true},
		{"setting-group:" + domain + "/confirm", pb.WireType_BOOL, true},
		{domain + "/MMXU1.TotW.mag.f", pb.WireType_FLOAT32, false},
		{domain + "/MMXU1.TotW.mag.f[XX]", pb.WireType_FLOAT32, false},
	} {
		_, err := p.Validate(item(1, tc.addr, tc.w, ""))
		if (err == nil) != tc.ok {
			t.Errorf("%s as %s: %v", tc.addr, tc.w, err)
		}
	}
}
