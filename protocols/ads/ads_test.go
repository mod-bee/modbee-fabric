// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/server"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

var plcAddr = ams.Addr{NetID: ams.NetID{192, 0, 2, 10, 1, 1}, Port: 851}

const structID, realID, intID, stringID, enumID = 65, 4, 2, 30, 2

func le16(v ...int16) (b []byte) {
	for _, x := range v {
		b = binary.LittleEndian.AppendUint16(b, uint16(x))
	}
	return b
}
func le32(v ...uint32) (b []byte) {
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, x)
	}
	return b
}
func real4(v ...float32) (b []byte) {
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(x))
	}
	return b
}
func text(s string, n int) []byte { return append([]byte(s), make([]byte, n+1-len(s))...) }

// motor is a structure of the simulated PLC: its members lie apart by wide, which an online change moves.
func motor(wide uint32) adscodec.DataType {
	return adscodec.DataType{Name: "ST_Motor", DataType: structID, Size: 24 + wide, Members: []adscodec.DataType{
		{Name: "fSpeed", Type: "REAL", DataType: realID, Size: 4, Offset: wide},
		{Name: "nStarts", Type: "INT", DataType: intID, Size: 2, Offset: 4 + wide},
		{Name: "eMode", Type: "E_Mode", DataType: enumID, Size: 2, Offset: 6 + wide},
		{Name: "aLimits", Type: "ARRAY [1..2] OF REAL", DataType: realID, Size: 8, Offset: 8 + wide, Dimensions: []adscodec.Dimension{{Lower: 1, Length: 2}}},
		{Name: "sTag", Type: "STRING(7)", DataType: stringID, Size: 8, Offset: 16 + wide},
	}}
}

func motorBytes(wide int, speed float32, starts, mode int16) []byte {
	b := append(make([]byte, wide), real4(speed)...)
	b = append(b, le16(starts, mode)...)
	b = append(b, real4(1, 2)...)
	return append(b, text("M1", 7)...)
}

func plcTypes(wide uint32) []adscodec.DataType {
	return []adscodec.DataType{
		{Name: "E_Mode", Type: "INT", DataType: enumID, Size: 2, Enum: []adscodec.EnumValue{{Name: "Off", Value: int64(0)}, {Name: "Auto", Value: int64(1)}, {Name: "Hand", Value: int64(2)}}},
		motor(wide),
		{Name: "ARRAY [0..9] OF INT", Type: "INT", DataType: intID, Size: 20, Dimensions: []adscodec.Dimension{{Length: 10}}},
		{Name: "ARRAY [0..1,1..3] OF INT", Type: "INT", DataType: intID, Size: 12, Dimensions: []adscodec.Dimension{{Length: 2}, {Lower: 1, Length: 3}}},
		{Name: "ARRAY [1..2] OF E_Mode", Type: "E_Mode", DataType: enumID, Size: 4, Dimensions: []adscodec.Dimension{{Lower: 1, Length: 2}}},
		{Name: "ARRAY [1..2] OF REAL", Type: "REAL", DataType: realID, Size: 8, Dimensions: []adscodec.Dimension{{Lower: 1, Length: 2}}},
		{Name: "AppInfo", DataType: structID, Size: 8, Members: []adscodec.DataType{
			{Name: "OnlineChangeCnt", Type: "UDINT", DataType: 19, Size: 4},
			{Name: "AppTimestamp", Type: "DT", DataType: 19, Size: 4, Offset: 4}}},
	}
}

func plcSymbols(wide int) []server.Symbol {
	return []server.Symbol{
		{Name: "TwinCAT_SystemInfoVarList._AppInfo", Type: "AppInfo", Data: le32(0, 1700000000)},
		{Name: "MAIN.fSpeed", Type: "REAL", Writable: true, Data: real4(12.5), Comment: "Line speed"},
		{Name: "MAIN.nCount", Type: "INT", Writable: true, Data: le16(-7)},
		{Name: "MAIN.nBig", Type: "UDINT", Writable: true, Data: le32(4000000000)},
		{Name: "MAIN.nTotal", Type: "ULINT", Writable: true, Data: binary.LittleEndian.AppendUint64(nil, math.MaxUint64)},
		{Name: "MAIN.bRun", Type: "BOOL", Writable: true, Data: []byte{1}},
		{Name: "MAIN.sName", Type: "STRING(20)", Writable: true, Data: text("Pump", 20)},
		{Name: "MAIN.sUnit", Type: "STRING(5)", Writable: true, Data: text("\xb0C", 5)},
		{Name: "MAIN.tDelay", Type: "TIME", Writable: true, Data: le32(1500)},
		{Name: "MAIN.tod", Type: "TOD", Writable: true, Data: le32(27000000)},
		{Name: "MAIN.dt", Type: "DT", Writable: true, Data: le32(1767225599)},
		{Name: "MAIN.eMode", Type: "E_Mode", Writable: true, Data: le16(2)},
		{Name: "MAIN.aValues", Type: "ARRAY [0..9] OF INT", Writable: true, Data: le16(0, 1, 2, 3, 4, 5, 6, 7, 8, 9)},
		{Name: "MAIN.aGrid", Type: "ARRAY [0..1,1..3] OF INT", Writable: true, Data: le16(1, 2, 3, 4, 5, 6)},
		{Name: "MAIN.aModes", Type: "ARRAY [1..2] OF E_Mode", Writable: true, Data: le16(1, 0)},
		{Name: "MAIN.stMotor", Type: "ST_Motor", Writable: true, Data: motorBytes(wide, 50, 3, 1)},
		{Name: "GVL.nFixed", Type: "INT", Data: le16(42)},
	}
}

type plc struct {
	*server.Server
	port int
}

// startPLC is a simulated controller on this machine, which lets everybody in.
func startPLC(t *testing.T, opts ...server.Option) *plc {
	t.Helper()
	if len(opts) == 0 {
		opts = []server.Option{server.InsecureAllowAnyClient()}
	}
	s, err := server.New(plcAddr, append(opts, server.WithInfo(adscodec.DeviceInfo{Name: "Plc30 App", Major: 3, Minor: 1, Build: 4024}))...)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTypes(plcTypes(0)...); err != nil {
		t.Fatal(err)
	}
	for _, sym := range plcSymbols(0) {
		if err := s.AddSymbol(sym); err != nil {
			t.Fatal(sym.Name, err)
		}
	}
	if err := s.AddArea(0xF020, 64, true); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return &plc{Server: s, port: ln.Addr().(*net.TCPAddr).Port}
}

func (p *plc) config(more map[string]any) string {
	c := map[string]any{"host": "127.0.0.1", "port": p.port, "targetAmsNetId": plcAddr.NetID.String(), "sourceAmsNetId": "192.0.2.20.1.1", "timeoutMs": 2000}
	for k, v := range more {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return string(b)
}

func dialPLC(t *testing.T, p *plc) *conn {
	t.Helper()
	c, err := New().Dial(t.Context(), p.config(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func item(a string, w pb.WireType, count uint32) *pb.Item {
	return &pb.Item{ItemId: 1, Address: a, WireType: w, Count: count, BitIndex: -1}
}

// readOne is a value as Go has it: a list or a structure as its JSON, nil when it is bad.
func readOne(t *testing.T, c drv.Conn, it *pb.Item) any {
	t.Helper()
	v, err := c.Read(t.Context(), []*pb.Item{it})
	if err != nil {
		t.Fatalf("%s: %v", it.GetAddress(), err)
	}
	if v[0].GetQuality() != drv.QualityGood {
		return nil
	}
	if j, ok := v[0].GetV().(*pb.Value_Json); ok {
		return j.Json
	}
	x, err := drv.FromValue(v[0])
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func write(t *testing.T, c drv.Conn, it *pb.Item, v any) string {
	t.Helper()
	st, err := c.Write(t.Context(), []*pb.WriteItem{{Item: it, Value: drv.ToValue(1, v, 0)}})
	if err != nil {
		t.Fatalf("%s: %v", it.GetAddress(), err)
	}
	if st[0].GetOk() != (st[0].GetError() == "") {
		t.Fatalf("%s: ok %v with %q", it.GetAddress(), st[0].GetOk(), st[0].GetError())
	}
	return st[0].GetError()
}

func TestReadsEachKindOfVariable(t *testing.T) {
	c := dialPLC(t, startPLC(t))
	for _, k := range []struct {
		a     string
		w     pb.WireType
		count uint32
		want  any
	}{
		{"MAIN.fSpeed", pb.WireType_FLOAT32, 1, 12.5},
		{"main.FSPEED", pb.WireType_FLOAT64, 1, 12.5},
		{"MAIN.fSpeed", pb.WireType_INT16, 1, nil}, // a half is not rounded
		{"MAIN.nCount", pb.WireType_INT16, 1, int64(-7)},
		{"MAIN.nCount", pb.WireType_FLOAT64, 1, -7.0},
		{"MAIN.nCount", pb.WireType_UINT16, 1, nil},
		{"MAIN.nBig", pb.WireType_UINT32, 1, uint64(4000000000)},
		{"MAIN.nBig", pb.WireType_INT32, 1, nil},
		{"MAIN.nBig", pb.WireType_INT64, 1, int64(4000000000)},
		{"MAIN.nTotal", pb.WireType_UINT64, 1, uint64(math.MaxUint64)},
		{"MAIN.nTotal", pb.WireType_INT64, 1, nil},
		{"MAIN.bRun", pb.WireType_BOOL, 1, true},
		{"MAIN.sName", pb.WireType_STRING, 1, "Pump"},
		{"MAIN.sName", pb.WireType_INT16, 1, nil},
		{"MAIN.sUnit", pb.WireType_STRING, 1, "°C"},
		{"MAIN.tDelay", pb.WireType_UINT32, 1, uint64(1500)},
		{"MAIN.tod", pb.WireType_STRING, 1, "07:30:00"},
		{"MAIN.dt", pb.WireType_STRING, 1, "2025-12-31T23:59:59Z"},
		{"MAIN.eMode", pb.WireType_INT16, 1, int64(2)},
		{"MAIN.eMode", pb.WireType_STRING, 1, "Hand"},
		{"MAIN.aValues[3]", pb.WireType_INT16, 1, int64(3)},
		{"MAIN.aValues[7]", pb.WireType_INT16, 3, "[7,8,9]"},
		{"MAIN.aValues[8]", pb.WireType_INT16, 3, nil},
		{"MAIN.aValues", pb.WireType_INT16, 10, "[0,1,2,3,4,5,6,7,8,9]"},
		{"MAIN.aValues", pb.WireType_INT16, 2, "[0,1]"},
		{"MAIN.aValues", pb.WireType_INT16, 11, nil},
		{"MAIN.aValues", pb.WireType_INT16, 1, nil},
		{"MAIN.aValues", pb.WireType_JSON, 1, "[0,1,2,3,4,5,6,7,8,9]"},
		{"MAIN.aGrid", pb.WireType_JSON, 1, "[[1,2,3],[4,5,6]]"},
		{"MAIN.aGrid[1,2]", pb.WireType_INT16, 1, int64(5)},
		{"MAIN.aModes", pb.WireType_STRING, 2, `["Auto","Off"]`},
		{"MAIN.stMotor.fSpeed", pb.WireType_FLOAT32, 1, 50.0},
		{"MAIN.stMotor.aLimits[2]", pb.WireType_FLOAT32, 1, 2.0},
		{"MAIN.stMotor.eMode", pb.WireType_STRING, 1, "Auto"},
		{"MAIN.stMotor", pb.WireType_JSON, 1, `{"aLimits":[1,2],"eMode":1,"fSpeed":50,"nStarts":3,"sTag":"M1"}`},
		{"MAIN.stMotor", pb.WireType_INT16, 1, nil},
		{"MAIN.nCount", pb.WireType_BYTES, 1, []byte{0xf9, 0xff}},
		{"MAIN.nothing", pb.WireType_INT16, 1, nil},
		{"@state", pb.WireType_STRING, 1, "Run"},
		{"@state", pb.WireType_BOOL, 1, true},
		{"0xF020/0x1F408", pb.WireType_UINT16, 1, uint64(0)},
	} {
		got := readOne(t, c, item(k.a, k.w, k.count))
		if b, ok := got.([]byte); ok {
			if string(b) != string(k.want.([]byte)) {
				t.Errorf("%s: %x", k.a, b)
			}
			continue
		}
		if got != k.want {
			t.Errorf("%s as %v×%d: %v (%T), want %v", k.a, k.w, k.count, got, got, k.want)
		}
	}
}

func TestWritesWhatFitsAndNothingElse(t *testing.T) {
	p := startPLC(t)
	c := dialPLC(t, p)
	for _, k := range []struct {
		a     string
		w     pb.WireType
		count uint32
		v     any
		at    string
		want  []byte
	}{
		{"MAIN.fSpeed", pb.WireType_FLOAT32, 1, 1.5, "MAIN.fSpeed", real4(1.5)},
		{"MAIN.nCount", pb.WireType_INT16, 1, int64(300), "MAIN.nCount", le16(300)},
		{"MAIN.nCount", pb.WireType_FLOAT64, 1, 12.0, "MAIN.nCount", le16(12)},
		{"MAIN.bRun", pb.WireType_BOOL, 1, false, "MAIN.bRun", []byte{0}},
		{"MAIN.sName", pb.WireType_STRING, 1, "Fan", "MAIN.sName", text("Fan", 20)[:4]},
		{"MAIN.sUnit", pb.WireType_STRING, 1, "°F", "MAIN.sUnit", []byte("\xb0F\x00")},
		{"MAIN.tDelay", pb.WireType_UINT32, 1, uint64(250), "MAIN.tDelay", le32(250)},
		{"MAIN.tod", pb.WireType_STRING, 1, "00:00:01", "MAIN.tod", le32(1000)},
		{"MAIN.dt", pb.WireType_STRING, 1, "2025-12-31T23:59:59Z", "MAIN.dt", le32(1767225599)},
		{"MAIN.eMode", pb.WireType_STRING, 1, "Auto", "MAIN.eMode", le16(1)},
		{"MAIN.eMode", pb.WireType_INT16, 1, int64(2), "MAIN.eMode", le16(2)},
		{"MAIN.aValues[4]", pb.WireType_INT16, 1, int64(44), "MAIN.aValues", le16(0, 1, 2, 3, 44, 5, 6, 7, 8, 9)},
		{"MAIN.aValues[1]", pb.WireType_INT16, 2, []any{11.0, 12.0}, "MAIN.aValues", le16(0, 11, 12, 3, 44, 5, 6, 7, 8, 9)},
		{"MAIN.aValues", pb.WireType_JSON, 1, []any{9.0, 8.0, 7.0, 6.0, 5.0, 4.0, 3.0, 2.0, 1.0, 0.0}, "MAIN.aValues", le16(9, 8, 7, 6, 5, 4, 3, 2, 1, 0)},
		{"MAIN.aGrid", pb.WireType_JSON, 1, []any{[]any{6.0, 5.0, 4.0}, []any{3.0, 2.0, 1.0}}, "MAIN.aGrid", le16(6, 5, 4, 3, 2, 1)},
		{"0xF020/0x1F408", pb.WireType_UINT16, 1, uint64(513), "", nil},
	} {
		if e := write(t, c, item(k.a, k.w, k.count), k.v); e != "" {
			t.Errorf("%s = %v: %s", k.a, k.v, e)
			continue
		}
		if k.at == "" {
			if got := readOne(t, c, item(k.a, k.w, k.count)); got != k.v {
				t.Errorf("%s: %v", k.a, got)
			}
			continue
		}
		if b, err := p.Value(k.at); err != nil || !strings.HasPrefix(string(b), string(k.want)) {
			t.Errorf("%s = %v: the PLC has %x, want %x (%v)", k.a, k.v, b, k.want, err)
		}
	}
	for _, k := range []struct {
		a     string
		w     pb.WireType
		count uint32
		v     any
		says  string
	}{
		{"MAIN.nCount", pb.WireType_INT32, 1, int64(40000), "does not fit"},
		{"MAIN.nCount", pb.WireType_FLOAT64, 1, 1.5, "does not fit"},
		{"MAIN.sName", pb.WireType_STRING, 1, strings.Repeat("x", 21), "does not fit"},
		{"MAIN.eMode", pb.WireType_STRING, 1, "Sideways", "does not fit"},
		{"MAIN.tDelay", pb.WireType_FLOAT64, 1, -1.0, "does not fit"},
		{"MAIN.aValues", pb.WireType_INT16, 2, []any{1.0, 2.0}, "has 10 elements"},
		{"MAIN.stMotor", pb.WireType_JSON, 1, map[string]any{"fNope": 1.0}, "does not fit"},
		{"GVL.nFixed", pb.WireType_INT16, 1, int64(1), "only be read"},
		{"MAIN.gone", pb.WireType_INT16, 1, int64(1), "no variable MAIN.gone"},
		{"@state", pb.WireType_STRING, 1, "Stop", "only be read"},
	} {
		if e := write(t, c, item(k.a, k.w, k.count), k.v); !strings.Contains(e, k.says) {
			t.Errorf("%s = %v: %q, want %q", k.a, k.v, e, k.says)
		}
	}
}

// The members given are written and the others stay what the PLC made of them meanwhile.
func TestWritesTheMembersGivenOfAStructure(t *testing.T) {
	p := startPLC(t)
	c := dialPLC(t, p)
	if err := p.SetValue("MAIN.stMotor.nStarts", le16(99)); err != nil {
		t.Fatal(err)
	}
	if e := write(t, c, item("MAIN.stMotor", pb.WireType_JSON, 1), map[string]any{"fSpeed": 75.0, "eMode": "Hand", "aLimits": []any{5.0, 6.0}}); e != "" {
		t.Fatal(e)
	}
	want := `{"aLimits":[5,6],"eMode":2,"fSpeed":75,"nStarts":99,"sTag":"M1"}`
	if got := readOne(t, c, item("MAIN.stMotor", pb.WireType_JSON, 1)); got != want {
		t.Errorf("%v, want %s", got, want)
	}
}

// After an online change the first read already has the values of the new layout, and @program is another text.
func TestAnOnlineChangeIsNoticedByTheReadItself(t *testing.T) {
	p := startPLC(t)
	c := dialPLC(t, p)
	pl := c.Plan([]*pb.Item{item("MAIN.stMotor", pb.WireType_JSON, 1), item("@program", pb.WireType_STRING, 1), item("MAIN.nNew", pb.WireType_INT16, 1)})
	first, err := pl.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first[1].GetS() == "" || first[2].GetQuality() == drv.QualityGood {
		t.Fatal(first)
	}
	change := server.Program{Types: plcTypes(4), Writable: true, Set: []server.Value{{Name: changeCount, Data: le32(1)}}}
	for _, s := range append(plcSymbols(4), server.Symbol{Name: "MAIN.nNew", Type: "INT", Data: le16(5)}) {
		sym := adscodec.Symbol{Name: s.Name, Type: s.Type, Size: uint32(len(s.Data)), Comment: s.Comment}
		change.Symbols = append(change.Symbols, sym)
		change.Values = append(change.Values, server.Value{Name: s.Name, Data: s.Data})
	}
	if _, err := p.OnlineChange(change); err != nil {
		t.Fatal(err)
	}
	second, err := pl.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"aLimits":[1,2],"eMode":1,"fSpeed":50,"nStarts":3,"sTag":"M1"}`; second[0].GetJson() != want {
		t.Errorf("%v, want %s", second[0], want)
	}
	if second[1].GetS() == first[1].GetS() || second[1].GetS() == "" {
		t.Errorf("@program stayed %q", second[1].GetS())
	}
	if second[2].GetI() != 5 {
		t.Errorf("the new variable: %v", second[2])
	}
	if third, _ := pl.Read(t.Context()); third[1].GetS() != second[1].GetS() {
		t.Error("@program changed with nothing changed")
	}
}

// Two connections of the gateway and a test share the one line a controller keeps for this machine.
func TestConnectionsToOneControllerShareALine(t *testing.T) {
	p := startPLC(t)
	proto := New()
	a, err := proto.Dial(t.Context(), p.config(nil))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Dial(t.Context(), p.config(nil))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(p.Clients()); n != 1 {
		t.Errorf("%d lines", n)
	}
	_ = b.Close()
	if got := readOne(t, a, item("MAIN.nCount", pb.WireType_INT16, 1)); got != int64(-7) {
		t.Errorf("after the other closed: %v", got)
	}
	_ = a.Close()
	_ = a.Close()
	for until := time.Now().Add(3 * time.Second); len(p.Clients()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the line stayed open")
		}
	}
	if a, err = proto.Dial(t.Context(), p.config(nil)); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
}

// withoutSums stands before a PLC and refuses the requests for many variables at once, as a small controller does.
func withoutSums(t *testing.T, port int) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			from, err := ln.Accept()
			if err != nil {
				return
			}
			to, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(from, to); _ = from.Close() }()
			go func() {
				defer func() { _ = to.Close() }()
				for {
					head := make([]byte, 6)
					if _, err := io.ReadFull(from, head); err != nil {
						return
					}
					b := make([]byte, binary.LittleEndian.Uint32(head[2:]))
					if _, err := io.ReadFull(from, b); err != nil {
						return
					}
					if group := append(b, 0, 0, 0, 0)[33]; b[16] != 9 || group != 0xF0 || b[32] < 0x80 || b[32] > 0x86 {
						_, _ = to.Write(append(head, b...))
						continue
					}
					answer := append(slices.Clone(b[8:16]), b[:8]...)
					answer = append(answer, 9, 0, 5, 0, 8, 0, 0, 0, 0, 0, 0, 0)
					answer = append(answer, b[28:32]...)
					answer = append(answer, le32(uint32(adscodec.CodeServiceNotSupported), 0)...)
					_, _ = from.Write(append([]byte{0, 0, byte(len(answer)), 0, 0, 0}, answer...))
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestAPlcWithoutSumCommandsIsReadOneByOne(t *testing.T) {
	p := startPLC(t)
	p.port = withoutSums(t, p.port)
	proto := New()
	c, err := proto.Dial(t.Context(), p.config(nil))
	if err != nil {
		t.Fatal(err)
	}
	items := []*pb.Item{item("MAIN.nCount", pb.WireType_INT16, 1), item("MAIN.fSpeed", pb.WireType_FLOAT32, 1), item("MAIN.no", pb.WireType_INT16, 1)}
	defer func() { _ = c.Close() }()
	v, err := c.Read(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	if v[0].GetI() != -7 || v[1].GetD() != 12.5 || v[2].GetQuality() == drv.QualityGood {
		t.Error(v)
	}
	if e := write(t, c, items[0], int64(5)); e != "" {
		t.Error(e)
	}
}

func TestSaysWhatToDoAboutAFailedConnection(t *testing.T) {
	key := func(p *plc, more map[string]any) string {
		t.Helper()
		_, err := New().Dial(t.Context(), p.config(more))
		var pr *drv.Problem
		if !errors.As(err, &pr) {
			t.Errorf("%v: %v", more, err)
			return ""
		}
		return pr.Key
	}
	open := startPLC(t)
	if k := key(open, map[string]any{"targetAmsPort": 852}); k != "ads-port" {
		t.Errorf("another PLC runtime: %q", k)
	}
	if k := key(open, map[string]any{"targetAmsNetId": "1.2.3.4.1.1"}); k != "ads-net-id" {
		t.Errorf("another Net ID: %q", k)
	}
	shut := startPLC(t, server.WithRoute(ams.NetID{192, 0, 2, 99, 1, 1}, netip.MustParseAddr("127.0.0.1")))
	if k := key(shut, map[string]any{"timeoutMs": 500}); k != "ads-route" {
		t.Errorf("no route: %q", k)
	}
}

func TestIdentityNamesThePlc(t *testing.T) {
	c := dialPLC(t, startPLC(t))
	id, err := c.Identity(context.Background())
	if err != nil || id != "Plc30 App 3.1.4024 at AMS 192.0.2.10.1.1, port 851 answered, Run" {
		t.Errorf("%q %v", id, err)
	}
}

func TestBrowsesThePlc(t *testing.T) {
	c := dialPLC(t, startPLC(t))
	list := func(from string) map[string]*pb.BrowseNode {
		out := map[string]*pb.BrowseNode{}
		if err := c.Browse(t.Context(), &pb.BrowseRequest{From: from}, func(n *pb.BrowseNode) error { out[n.GetAddress()] = n; return nil }); err != nil {
			t.Fatal(from, err)
		}
		return out
	}
	top := list("")
	if len(top) != 4 || !top["MAIN"].GetHasChildren() || top["GVL"] == nil || top["@program"] == nil {
		t.Errorf("top: %v", top)
	}
	main := list("MAIN")
	if n := main["MAIN.fSpeed"]; n.GetWireType() != pb.WireType_FLOAT32 || n.GetDescription() != "Line speed (REAL)" || n.GetName() != "fSpeed" || !n.GetWritable() {
		t.Errorf("fSpeed: %v", n)
	}
	if n := main["MAIN.aValues"]; n.GetCount() != 10 || n.GetWireType() != pb.WireType_INT16 || !n.GetHasChildren() {
		t.Errorf("aValues: %v", n)
	}
	if n := main["MAIN.eMode"]; len(n.GetValueTexts().GetEntries()) != 3 || n.GetValueTexts().GetEntries()[2].GetText() != "Hand" {
		t.Errorf("eMode: %v", n)
	}
	if n := main["MAIN.stMotor"]; n.GetWireType() != pb.WireType_JSON || !n.GetHasChildren() {
		t.Errorf("stMotor: %v", n)
	}
	if list("GVL")["GVL.nFixed"].GetWritable() {
		t.Error("a variable that is only read is offered to write")
	}
	for from, want := range map[string]string{"MAIN.stMotor": "MAIN.stMotor.sTag", "MAIN.stMotor.aLimits": "MAIN.stMotor.aLimits[2]", "MAIN.aGrid": "MAIN.aGrid[1,3]"} {
		if list(from)[want] == nil {
			t.Errorf("%s has no %s: %v", from, want, list(from))
		}
	}
	// Every point the browse offers is one the driver reads.
	for a, n := range main {
		if n.GetReadable() && readOne(t, c, item(a, n.GetWireType(), n.GetCount())) == nil {
			t.Errorf("%s is offered as %v×%d and not read", a, n.GetWireType(), n.GetCount())
		}
	}
}

// A variable that is another type after an online change is read as what it is now, and written as that.
func TestATypeChangedByAnOnlineChange(t *testing.T) {
	p := startPLC(t)
	c := dialPLC(t, p)
	it := item("MAIN.nCount", pb.WireType_FLOAT64, 1)
	pl := c.Plan([]*pb.Item{it})
	if v, err := pl.Read(t.Context()); err != nil || v[0].GetD() != -7 {
		t.Fatal(v, err)
	}
	change := server.Program{Types: plcTypes(0), Writable: true, Set: []server.Value{{Name: changeCount, Data: le32(1)}}}
	for _, s := range plcSymbols(0) {
		if s.Name == "MAIN.nCount" {
			s.Type, s.Data = "REAL", real4(12.3)
		}
		change.Symbols = append(change.Symbols, adscodec.Symbol{Name: s.Name, Type: s.Type, Size: uint32(len(s.Data))})
		change.Values = append(change.Values, server.Value{Name: s.Name, Data: s.Data})
	}
	if _, err := p.OnlineChange(change); err != nil {
		t.Fatal(err)
	}
	if v, err := pl.Read(t.Context()); err != nil || float32(v[0].GetD()) != 12.3 {
		t.Errorf("as a REAL it is %v, %v", v, err)
	}
	if why := write(t, c, it, 4.5); why != "" {
		t.Error(why)
	}
	if got := readOne(t, c, it); got != 4.5 {
		t.Errorf("written as a REAL it is %v", got)
	}
}

// Two controllers set up from one image have the same AMS Net ID: each is reached by its own address.
func TestTwoControllersWithOneNetID(t *testing.T) {
	first, second := startPLC(t), startPLC(t)
	if err := second.SetValue("MAIN.nCount", le16(99)); err != nil {
		t.Fatal(err)
	}
	proto := New()
	for want, p := range map[int64]*plc{-7: first, 99: second} {
		c, err := proto.Dial(t.Context(), p.config(nil))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if got := readOne(t, c, item("MAIN.nCount", pb.WireType_INT16, 1)); got != want {
			t.Errorf("read %v, not %v", got, want)
		}
	}
}
