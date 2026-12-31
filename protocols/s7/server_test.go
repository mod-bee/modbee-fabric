// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/otfabric/go-s7comm/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// libraryServer: go-s7comm's own test server, which answers as a CPU does (timers and counters by element, refused
// timer and counter writes, the PDU it grants), with DB1, merkers, outputs, T0..T3 and C0..C1.
func libraryServer(t testing.TB, pdu int) (*server.Server, drv.Conn) {
	t.Helper()
	srv, addr := startServer(t, pdu)
	c, err := New().Dial(context.Background(), configOf(addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return srv, c
}

func configOf(a net.Addr) string {
	return fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"rack":0,"slot":2,"timeoutMs":2000}`, a.(*net.TCPAddr).Port)
}

func startServer(t testing.TB, pdu int) (*server.Server, net.Addr) {
	t.Helper()
	srv, err := server.New(server.Config{MaxPDUSize: pdu})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		srv.RegisterDB(1, make([]byte, 2000), server.AreaOptions{}),
		srv.RegisterArea(server.AreaMerkers, make([]byte, 64), server.AreaOptions{}),
		srv.RegisterArea(server.AreaOutputs, make([]byte, 16), server.AreaOptions{}),
		srv.RegisterArea(server.AreaTimers, []byte{0x25, 0x85, 0x20, 0x00, 0x00, 0x11, 0x12, 0x34}, server.AreaOptions{}),
		srv.RegisterArea(server.AreaCounters, []byte{0x00, 0x17, 0x09, 0x99}, server.AreaOptions{}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), ln) }()
	t.Cleanup(func() { _ = srv.Close(); <-done })
	return srv, ln.Addr()
}

func TestS7AgainstTheLibraryServer(t *testing.T) {
	_, c := libraryServer(t, 240)
	ctx := context.Background()
	str := typed(4, "%DB1.DBB100", pb.WireType_STRING, "WSTRING", 8)
	dtl := typed(5, "%DB1.DBB300", pb.WireType_DATETIME, "DTL", 0)
	arr := it(6, "%DB1.DBW1000", pb.WireType_INT16)
	arr.Count = 400 // 800 bytes: more than one PDU, read in pieces
	items := []*pb.Item{
		it(1, "%DB1.DBW0", pb.WireType_INT16), it(2, "%MD4", pb.WireType_FLOAT32), it(3, "%Q1.6", pb.WireType_BOOL), str, dtl, arr,
		it(7, "%T0", pb.WireType_UINT32), it(8, "%C1", pb.WireType_UINT16), it(9, "%DB7.DBW0", pb.WireType_INT16),
	}
	vals := make([]*pb.Value, 0, len(items))
	for _, v := range []any{int64(-7), 2.5, true, "Grüße", "2026-10-26T08:30:15.25"} {
		vals = append(vals, drv.ToValue(0, v, 0))
	}
	list := make([]any, 400)
	for i := range list {
		list[i] = i - 200
	}
	vals = append(vals, drv.ToValue(0, list, 0))
	writes := make([]*pb.WriteItem, len(vals))
	for i, v := range vals {
		writes[i] = &pb.WriteItem{Item: items[i], Value: v}
	}
	writes = append(writes, &pb.WriteItem{Item: items[6], Value: drv.ToValue(0, int64(10), 0)}) // a CPU refuses a timer write
	st, err := c.Write(ctx, writes)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range st {
		if s.GetOk() != (i < 6) {
			t.Errorf("write %d: %+v", i, s)
		}
	}
	got, err := c.Read(ctx, items)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-7", "2.5", "true", `"Grüße"`, `"2026-10-26T08:30:15.250000000"`, "", "585000", "999", "bad"}
	for i, v := range got {
		if i == 5 {
			continue
		}
		if s := show(v); s != want[i] {
			t.Errorf("%s: %s, want %s", items[i].Address, s, want[i])
		}
	}
	if s := show(got[5]); len(s) < 20 || s[:15] != "[-200,-199,-198" {
		t.Errorf("the array: %.40s", s)
	}
	// The test server holds no system status lists: the CPU's own points read bad, the link stays up.
	sys, err := c.Read(ctx, []*pb.Item{it(10, "CPU:STATE", pb.WireType_STRING)})
	if err != nil || sys[0].GetQuality() == drv.QualityGood {
		t.Errorf("CPU:STATE on a server without system status lists: %v, %v", sys, err)
	}
}

func show(v *pb.Value) string {
	if v.GetQuality() != drv.QualityGood {
		return "bad"
	}
	switch x := v.GetV().(type) {
	case *pb.Value_I:
		return fmt.Sprint(x.I)
	case *pb.Value_U:
		return fmt.Sprint(x.U)
	case *pb.Value_D:
		return fmt.Sprint(x.D)
	case *pb.Value_B:
		return fmt.Sprint(x.B)
	case *pb.Value_S:
		return fmt.Sprintf("%q", x.S)
	case *pb.Value_Json:
		return x.Json
	}
	return "?"
}
