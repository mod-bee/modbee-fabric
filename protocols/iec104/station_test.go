// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// testStation is a controlled station on go-iec60870-5's own server: common address 47, a point of every monitored
// type, commands that set the point at their address (and report it back), counters, the system commands, files.
type testStation struct {
	t   *testing.T
	srv *server.Server
	ln  net.Listener

	mu       sync.Mutex
	points   map[asdu.IOA]asdu.InformationObject
	commands []*asdu.ASDU // every command received, select and execute
	clock    time.Time
	resets   []uint8
	tests    int
	frozen   int
	files    map[[2]uint32][]byte
	gis      int           // interrogations asked
	slowGI   time.Duration // an interrogation's points are sent this long after it is confirmed
	// moves, when set, is what the station does with a command it confirmed, in place of reporting the point at once.
	answersAs map[asdu.Cause]asdu.Cause // by the cause asked with; none: as the standard says
	moves     func(s *server.Session, req *asdu.ASDU)
}

var stationTime = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

func startStation(t *testing.T, opts ...server.Option) *testStation {
	t.Helper()
	return startStationOn(t, nil, opts...)
}

// startStationOn starts the station on a listener `wrap` makes of a TCP one (a TLS listener), when given.
func startStationOn(t *testing.T, wrap func(net.Listener) net.Listener, opts ...server.Option) *testStation {
	t.Helper()
	ts := &testStation{t: t, files: map[[2]uint32][]byte{{1000, 3}: []byte("disturbance record")}}
	ts.points = map[asdu.IOA]asdu.InformationObject{
		11: asdu.MeasuredFloat{IOA: 11, Value: 20.5},
		12: asdu.SinglePoint{IOA: 12, Value: true},
		13: asdu.DoublePoint{IOA: 13, Value: asdu.DoubleOn},
		14: asdu.StepPosition{IOA: 14, Value: -5, Transient: true},
		15: asdu.Bitstring32{IOA: 15, Value: 0xDEADBEEF},
		16: asdu.MeasuredNormalized{IOA: 16, Value: 16384},
		17: asdu.MeasuredScaled{IOA: 17, Value: -1234},
		18: asdu.PackedSinglePoints{IOA: 18, Status: 0x00F0, Changed: 0x0010},
		19: asdu.SinglePoint{IOA: 19, Value: true, Time: asdu.Timestamp{Time: stationTime}},
		20: asdu.ProtectionEvent{IOA: 20, State: asdu.DoubleOn, Elapsed: 120, Time: asdu.Timestamp{Time: stationTime}},
		21: asdu.ProtectionStart{IOA: 21, Events: asdu.StartGeneral | asdu.StartL2, Duration: 40, Time: asdu.Timestamp{Time: stationTime}},
		22: asdu.ProtectionOutput{IOA: 22, Circuits: asdu.OutputL3, Operating: 7, Time: asdu.Timestamp{Time: stationTime}},
		23: asdu.MeasuredNormalized{IOA: 23, Value: -8192},
		30: asdu.MeasuredFloat{IOA: 30, Value: 1},
	}
	mux := server.NewMux()
	mux.HandleFunc(asdu.C_IC_NA_1, ts.interrogation)
	mux.HandleFunc(asdu.C_CI_NA_1, ts.counters)
	mux.HandleFunc(asdu.C_RD_NA_1, ts.read)
	mux.HandleFunc(asdu.C_CS_NA_1, func(s *server.Session, req *asdu.ASDU) {
		ts.mu.Lock()
		ts.clock = req.Objects[0].(asdu.ClockSync).Time.Time
		ts.mu.Unlock()
		_ = s.Confirm(req)
	})
	mux.HandleFunc(asdu.C_TS_TA_1, func(s *server.Session, req *asdu.ASDU) {
		ts.mu.Lock()
		ts.tests++
		ts.mu.Unlock()
		_ = s.Confirm(req)
	})
	mux.HandleFunc(asdu.C_RP_NA_1, func(s *server.Session, req *asdu.ASDU) {
		ts.mu.Lock()
		ts.resets = append(ts.resets, req.Objects[0].(asdu.ResetProcess).Qualifier)
		ts.mu.Unlock()
		_ = s.Confirm(req)
	})
	for _, typ := range []asdu.TypeID{asdu.C_SC_NA_1, asdu.C_SC_TA_1, asdu.C_DC_NA_1, asdu.C_DC_TA_1, asdu.C_RC_NA_1, asdu.C_RC_TA_1,
		asdu.C_SE_NA_1, asdu.C_SE_TA_1, asdu.C_SE_NB_1, asdu.C_SE_TB_1, asdu.C_SE_NC_1, asdu.C_SE_TC_1, asdu.C_BO_NA_1, asdu.C_BO_TA_1} {
		mux.HandleFunc(typ, ts.command)
	}
	for _, typ := range []asdu.TypeID{asdu.P_ME_NA_1, asdu.P_ME_NB_1, asdu.P_ME_NC_1, asdu.P_AC_NA_1} {
		mux.HandleFunc(typ, func(s *server.Session, req *asdu.ASDU) {
			ts.mu.Lock()
			ts.commands = append(ts.commands, req)
			ts.mu.Unlock()
			_ = s.Confirm(req)
		})
	}
	files := server.NewFileServer(server.FileSourceFunc(func(_ *server.Session, _ asdu.CommonAddr, ioa asdu.IOA, name uint16) (server.File, bool) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		data, ok := ts.files[[2]uint32{uint32(ioa), uint32(name)}]
		return server.NewFile(data, 8), ok
	}))
	files.Sink = ts
	files.Directory = func(_ *server.Session, _ asdu.CommonAddr, _ asdu.IOA) []asdu.FileDirectoryEntry {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		var out []asdu.FileDirectoryEntry
		for k, d := range ts.files {
			out = append(out, asdu.FileDirectoryEntry{IOA: asdu.IOA(k[0]), Name: uint16(k[1]), Length: uint32(len(d))})
		}
		return out
	}
	mux.Handle(files, server.FileTypes...)
	srv, err := server.New(mux, append([]server.Option{server.WithCommonAddrs(47)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serve := ln
	if wrap != nil {
		serve = wrap(ln)
	}
	go func() { _ = srv.Serve(serve) }()
	ts.srv, ts.ln = srv, ln
	t.Cleanup(func() { _ = srv.Close() })
	return ts
}

func (ts *testStation) AcceptFile(*server.Session, asdu.CommonAddr, asdu.IOA, uint16, int) bool {
	return true
}

func (ts *testStation) StoreFile(_ *server.Session, _ asdu.CommonAddr, ioa asdu.IOA, name uint16, f server.File) error {
	var data []byte
	for _, s := range f.Sections {
		data = append(data, s...)
	}
	ts.mu.Lock()
	ts.files[[2]uint32{uint32(ioa), uint32(name)}] = data
	ts.mu.Unlock()
	return nil
}

// port is where the station listens.
func (ts *testStation) port() int {
	_, p, _ := net.SplitHostPort(ts.ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

func (ts *testStation) interrogation(s *server.Session, req *asdu.ASDU) {
	_ = s.Confirm(req)
	ts.mu.Lock()
	ts.gis++
	slow := ts.slowGI
	var objs []asdu.InformationObject
	for _, o := range ts.points {
		objs = append(objs, o)
	}
	ts.mu.Unlock()
	answer := func() {
		for _, o := range objs {
			_ = s.Send(s.Context(), asdu.New(asdu.CauseInterrogatedStation, 47, o))
		}
		_ = s.Terminate(req)
	}
	if slow > 0 {
		go func() { time.Sleep(slow); answer() }()
		return
	}
	answer()
}

func (ts *testStation) interrogations() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.gis
}

func (ts *testStation) counters(s *server.Session, req *asdu.ASDU) {
	ci := req.Objects[0].(asdu.CounterInterrogation)
	_ = s.Confirm(req)
	if ci.Freeze != asdu.FreezeRead {
		ts.mu.Lock()
		ts.frozen++
		ts.mu.Unlock()
		return
	}
	ts.mu.Lock()
	total := asdu.IntegratedTotal{IOA: 40, Value: 1000 + int32(ts.frozen), Sequence: 3, Adjusted: true}
	ts.mu.Unlock()
	_ = s.Send(s.Context(), asdu.New(ci.Cause(), 47, total))
	_ = s.Terminate(req)
}

func (ts *testStation) read(s *server.Session, req *asdu.ASDU) {
	ioa := req.Objects[0].Address()
	if ioa == 50 { // a point only a read command reaches: not in the interrogation
		_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, 47, asdu.MeasuredScaled{IOA: 50, Value: 77}))
		return
	}
	_ = s.Reject(req, asdu.CauseUnknownIOA)
}

// answering has the station answer commands of a cause with another one, or not at all (unanswered).
func (ts *testStation) answering(asked, as asdu.Cause) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.answersAs = map[asdu.Cause]asdu.Cause{asked: as}
}

func (ts *testStation) movesAs(f func(s *server.Session, req *asdu.ASDU)) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.moves = f
}

// command confirms every command; an execution sets the point at its address and reports it back.
func (ts *testStation) command(s *server.Session, req *asdu.ASDU) {
	ts.mu.Lock()
	ts.commands = append(ts.commands, req)
	ts.mu.Unlock()
	if req.Objects[0].Address() == 99 { // a command the station refuses
		_ = s.Negative(req)
		return
	}
	ts.mu.Lock()
	as := ts.answersAs[req.Cause]
	ts.mu.Unlock()
	switch as {
	case 0:
		_ = s.Confirm(req)
	case unanswered:
		return
	default:
		_ = s.Send(s.Context(), &asdu.ASDU{Type: req.Type, Cause: as, CommonAddr: req.CommonAddr, Objects: req.Objects})
		return
	}
	ts.mu.Lock()
	moves := ts.moves
	ts.mu.Unlock()
	if moves != nil {
		moves(s, req)
		return
	}
	var fb asdu.InformationObject
	switch o := req.Objects[0].(type) {
	case asdu.SingleCommand:
		if !o.Select {
			fb = asdu.SinglePoint{IOA: o.IOA, Value: o.Value}
		}
	case asdu.DoubleCommand:
		if !o.Select {
			fb = asdu.DoublePoint{IOA: o.IOA, Value: o.Value}
		}
	case asdu.SetpointFloat:
		if !o.Select {
			ioa := o.IOA
			if ioa == 31 { // the command address of point 30
				ioa = 30
			}
			fb = asdu.MeasuredFloat{IOA: ioa, Value: o.Value}
		}
	case asdu.SetpointScaled:
		if !o.Select {
			fb = asdu.MeasuredScaled{IOA: o.IOA, Value: o.Value}
		}
	case asdu.SetpointNormalized:
		if !o.Select {
			fb = asdu.MeasuredNormalized{IOA: o.IOA, Value: o.Value}
		}
	case asdu.BitstringCommand:
		fb = asdu.Bitstring32{IOA: o.IOA, Value: o.Value}
	}
	if fb != nil {
		ts.mu.Lock()
		ts.points[fb.Address()] = fb
		ts.mu.Unlock()
		_ = s.Send(s.Context(), asdu.New(asdu.CauseReturnRemote, 47, fb))
	}
	_ = s.Terminate(req)
}

func (ts *testStation) received() []*asdu.ASDU {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]*asdu.ASDU(nil), ts.commands...)
}

// dialStation opens the driver's connection to stations with these extra settings.
func dialStation(t *testing.T, port int, extra map[string]any) drv.Conn {
	t.Helper()
	cfg := map[string]any{"host": "127.0.0.1", "port": port, "timeoutMs": 2000}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, string(raw))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func item(id uint32, address string, w pb.WireType, options ...string) *pb.Item {
	it := &pb.Item{ItemId: id, Address: address, WireType: w, BitIndex: -1}
	if len(options) > 0 {
		it.OptionsJson = options[0]
	}
	return it
}

func readOne(t *testing.T, c drv.Conn, it *pb.Item) *pb.Value {
	t.Helper()
	vals, err := c.Read(context.Background(), []*pb.Item{it})
	if err != nil {
		t.Fatalf("read %s: %v", it.GetAddress(), err)
	}
	return vals[0]
}

func writeOne(c drv.Conn, it *pb.Item, v *pb.Value) *pb.WriteStatus {
	v.ItemId = it.GetItemId()
	res, _ := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: v}})
	return res[0]
}

// eventually waits for cond, failing after a few seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("%s: not within 5 s", what)
}
