// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The addresses the catalog's pattern accepts are exactly the ones the driver's own check accepts. (The shared
// address-cases.json holds the same lists once the lead adds the 'serial' block; these are the driver's own.)
var accept = []string{
	"line", "field:3", "slice:1:2", "regex:T=([-0-9.]+)C", "regex:a|b", "ask:W\\r|line", "ask:W\\r|field:3",
	"when:^ST,|field:3", "ask:W\\r|when:^ST|slice:5:9", "ask:SP?\\r|regex:SP=(.+)", "send:SP {value}\\r", "send:SP {value}\\r|expect:^OK",
	"send:SP {value}\\r|init:0|expect:^OK SP=", "send:LAMP {value}\\r|init:0", "send:X\\x02{value}\\x03|init:", "when:a\\x7Cb|line",
	"modem:dtr", "modem:rts", "modem:cts", "modem:dsr", "modem:ri", "modem:dcd", "scan", "when:^]C1|scan",
}
var refuse = []string{
	"", "garbage", "field:0", "field:01", "field:", "slice:0:3", "slice:1:0", "slice:1", "regex:", "ask:|line", "ask:W\\r", "ask:W\\r|",
	"when:|line", "when:x", "send:", "send:|expect:x", "send:a|expect:", "send:a|bogus", "send:a|init:x|", "send:a|", "ask:a|ask:b|line",
	"when:x|ask:a|line", "Line", "modem:", "modem:tx", "modem:DTR", "modem:dtr|line", "ask:a|modem:cts",
	"ask:W\\r|scan", "ask:W\\r|when:x|scan", "when:|scan", "Scan", "scan:1", "scan|line", "when:x|ask:a|scan",
}

func TestAddressGrammarAgreesWithThePattern(t *testing.T) {
	re := regexp.MustCompile(AddressPattern)
	for _, a := range accept {
		if !re.MatchString(a) {
			t.Errorf("pattern refuses %q", a)
		}
		if _, err := parseAddress(a); err != nil {
			t.Errorf("driver refuses %q: %v", a, err)
		}
	}
	for _, a := range refuse {
		if re.MatchString(a) {
			t.Errorf("pattern accepts %q", a)
		}
		if _, err := parseAddress(a); err == nil {
			t.Errorf("driver accepts %q", a)
		}
	}
}

func TestValidateWireTypes(t *testing.T) {
	if _, err := New().Validate(&pb.Item{Address: "line", WireType: pb.WireType_INT16}); err == nil {
		t.Error("int16 is not a serial text type")
	}
	if _, err := New().Validate(&pb.Item{Address: "line", WireType: pb.WireType_FLOAT64, Count: 4}); err == nil {
		t.Error("arrays are not offered")
	}
	if _, err := New().Validate(&pb.Item{Address: "field:2", WireType: pb.WireType_UINT32}); err != nil {
		t.Error(err)
	}
}

func TestConvert(t *testing.T) {
	cases := []struct {
		in   string
		w    pb.WireType
		want any
	}{
		{"+  12.345kg", pb.WireType_FLOAT64, 12.345},
		{"ST,GS,+0012.345,kg", pb.WireType_FLOAT64, 12.345},
		{"-0.5", pb.WireType_FLOAT32, -0.5},
		{"T=23.5C", pb.WireType_FLOAT64, 23.5},
		{" 1.5e3 g", pb.WireType_FLOAT64, 1500.0},
		{"- 7", pb.WireType_INT32, int64(-7)},
		{"12.0", pb.WireType_INT32, int64(12)},
		{"9007199254740993", pb.WireType_INT64, int64(9007199254740993)},
		{"4000000000", pb.WireType_UINT32, uint64(4000000000)},
		{"On", pb.WireType_BOOL, true},
		{"NO", pb.WireType_BOOL, false},
		{"1", pb.WireType_BOOL, true},
		{"  hello  ", pb.WireType_STRING, "hello"},
	}
	for _, c := range cases {
		got, err := convert(c.in, c.w)
		if err != nil || got != c.want {
			t.Errorf("%q as %v: %v %v, want %v", c.in, c.w, got, err, c.want)
		}
	}
	for _, c := range []struct {
		in string
		w  pb.WireType
	}{
		{"ERR NO STABLE WEIGHT", pb.WireType_FLOAT64}, {"", pb.WireType_FLOAT64}, {"--", pb.WireType_INT32}, {"12.5", pb.WireType_INT32},
		{"-1", pb.WireType_UINT32}, {"5000000000", pb.WireType_INT32}, {"maybe", pb.WireType_BOOL}, {"2", pb.WireType_BOOL},
	} {
		if v, err := convert(c.in, c.w); err == nil {
			t.Errorf("%q as %v read %v, not an error", c.in, c.w, v)
		}
	}
}

func TestExtract(t *testing.T) {
	msg := "ST,GS,+0012.345,kg"
	for addr, want := range map[string]string{
		"line": msg, "field:3": "+0012.345", "field:4": "kg", "slice:1:2": "ST", "slice:7:9": "+0012.345",
		"regex:GS,(\\S+),kg": "+0012.345", "regex:[a-z]+$": "kg",
	} {
		p, err := parseAddress(addr)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := p.extract(msg, ","); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", addr, got, err, want)
		}
	}
	for _, addr := range []string{"field:5", "slice:15:9", "regex:zzz"} {
		p, _ := parseAddress(addr)
		if _, err := p.extract(msg, ","); err == nil {
			t.Errorf("%s found a value in %q", addr, msg)
		}
	}
	p, _ := parseAddress("field:2")
	if got, _ := p.extract("a   b  c", " "); got != "b" {
		t.Errorf("space separator: %q", got)
	}
}

func TestUnescape(t *testing.T) {
	got, err := unescape(`SP 5\r\n\t\x02\\`, encASCII)
	if err != nil || string(got) != "SP 5\r\n\t\x02\\" {
		t.Errorf("%q %v", got, err)
	}
	for _, bad := range []string{`\q`, `\x1`, `\xZZ`, `abc\`} {
		if _, err := unescape(bad, encASCII); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := unescape("é", encASCII); err == nil {
		t.Error("é is not ascii")
	}
	if b, _ := unescape("é", encLatin1); len(b) != 1 || b[0] != 0xe9 {
		t.Errorf("latin1: %v", b)
	}
}

func frames(t *testing.T, c Config, chunks ...string) []string {
	t.Helper()
	s, err := c.check()
	if err != nil {
		t.Fatal(err)
	}
	f := s.framer()
	var out []string
	for _, ch := range chunks {
		for _, m := range f.feed([]byte(ch)) {
			out = append(out, string(m))
		}
	}
	return out
}

func eq(a []string, b ...string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

func TestFraming(t *testing.T) {
	host := Config{Transport: "tcp", Host: "h", Port: 1}
	with := func(f func(*Config)) Config { c := host; f(&c); return c }
	if got := frames(t, host, "ab\r", "\ncd\r\n\r\nef"); !eq(got, "ab", "cd") {
		t.Errorf("crlf (split reads, empty skipped): %q", got)
	}
	if got := frames(t, with(func(c *Config) { c.Terminator = "lf" }), "ab\r\ncd\n"); !eq(got, "ab", "cd") {
		t.Errorf("lf: %q", got)
	}
	if got := frames(t, with(func(c *Config) { c.Terminator = "cr" }), "ab\r\ncd\r\n"); !eq(got, "ab", "cd") {
		t.Errorf("cr: %q", got)
	}
	if got := frames(t, with(func(c *Config) { c.Terminator = "etx"; c.StartByte = "02" }), "junk\x02ab\x03\x02c", "d\x03"); !eq(got, "ab", "cd") {
		t.Errorf("stx..etx: %q", got)
	}
	if got := frames(t, with(func(c *Config) { c.Terminator = "custom"; c.CustomTerminator = "0x3B 0x0A" }), "a;\nb;", "\n"); !eq(got, "a", "b") {
		t.Errorf("custom: %q", got)
	}
	if got := frames(t, with(func(c *Config) { c.Terminator = "fixed"; c.FixedLength = 4 }), "abcdef", "ghXYZ"); !eq(got, "abcd", "efgh") {
		t.Errorf("fixed: %q", got)
	}
	f := (&framer{term: []byte("\n")})
	if len(f.feed(make([]byte, maxMessage+10))) != 0 || len(f.buf) != 0 {
		t.Error("a message without a terminator must not grow forever")
	}
}

func TestConfigChecks(t *testing.T) {
	for name, c := range map[string]Config{
		"no port": {}, "no host": {Transport: "tcp", Port: 1}, "tcp no port": {Transport: "tcp", Host: "h"},
		"bad terminator": {SerialPort: "x", Terminator: "tab"}, "custom without bytes": {SerialPort: "x", Terminator: "custom"},
		"fixed without length": {SerialPort: "x", Terminator: "fixed"}, "bad start": {SerialPort: "x", StartByte: "zz"},
		"bad mode": {SerialPort: "x", Mode: "both"}, "bad encoding": {SerialPort: "x", Encoding: "ebcdic"}, "bad parity": {SerialPort: "x", Parity: "mark"},
	} {
		if _, err := c.check(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := (Config{SerialPort: "/dev/ttyUSB0"}).check(); err != nil {
		t.Error(err)
	}
}

// ---- a connection over an in-memory line -------------------------------------------------------------------------------

func rig(t *testing.T, c Config) (*conn, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	s, err := c.check()
	if err != nil {
		t.Fatal(err)
	}
	cn := newConn(a, s)
	t.Cleanup(func() { _ = cn.Close(); _ = b.Close() })
	return cn, b
}

func item(id uint32, addr string, w pb.WireType) *pb.Item {
	return &pb.Item{ItemId: id, Address: addr, WireType: w, BitIndex: -1}
}

func read(t *testing.T, c *conn, items ...*pb.Item) []*pb.Value {
	t.Helper()
	v, err := c.Read(context.Background(), items)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return v
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s: never", what)
}

func TestListenKeepsTheLatestMessagePerFilterAndGoesStale(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", StaleMs: 300})
	w := item(1, "when:^ST,|field:3", pb.WireType_FLOAT64)
	st := item(2, "when:^STATUS|regex:STATUS (.+)", pb.WireType_STRING)
	none := item(3, "when:^NEVER|line", pb.WireType_STRING)
	line := item(4, "line", pb.WireType_STRING)
	go func() { _, _ = io.WriteString(dev, "ST,GS,+0001.000,kg\r\nSTATUS READY\r\nST,GS,+0002.500,kg\r\n") }()
	eventually(t, "messages in", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.count == 3 })
	v := read(t, c, w, st, none, line) // first look: the filters start from the recent messages
	if f, _ := drv.FromValue(v[0]); v[0].Quality != drv.QualityGood || f != 2.5 {
		t.Errorf("weight: %v", v[0])
	}
	if s, _ := drv.FromValue(v[1]); s != "READY" {
		t.Errorf("status: %v", v[1])
	}
	if v[2].Quality != drv.QualityBad {
		t.Errorf("a message that never came reads %d", v[2].Quality)
	}
	if s, _ := drv.FromValue(v[3]); s != "ST,GS,+0002.500,kg" {
		t.Errorf("any message: the latest one: %v", s)
	}
	go func() { _, _ = io.WriteString(dev, "ST,GS,+0003.000,kg\r\n") }()
	eventually(t, "newer weight", func() bool { f, _ := drv.FromValue(read(t, c, w)[0]); return f == 3.0 })
	time.Sleep(400 * time.Millisecond)
	if q := read(t, c, w, st)[0].Quality; q != drv.QualityStale {
		t.Errorf("a message older than the stale time reads %d, not stale", q)
	}
}

func TestListenMessageWithNoNumberIsBadNeverZero(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x"})
	go func() { _, _ = io.WriteString(dev, "ERR NO STABLE WEIGHT\r\n") }()
	eventually(t, "message in", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.count == 1 })
	v := read(t, c, item(1, "line", pb.WireType_FLOAT64), item(2, "line", pb.WireType_STRING))
	if v[0].Quality != drv.QualityBad || v[0].V != nil {
		t.Errorf("no number: %v", v[0])
	}
	if v[1].Quality != drv.QualityGood {
		t.Errorf("as text it is fine: %v", v[1])
	}
}

func TestListenSilentDeviceFailsTheLinkInWords(t *testing.T) {
	c, _ := rig(t, Config{SerialPort: "x", StaleMs: 100, TimeoutMs: 100})
	time.Sleep(250 * time.Millisecond)
	_, err := c.Read(context.Background(), []*pb.Item{item(1, "line", pb.WireType_STRING)})
	if err == nil || !strings.Contains(err.Error(), "sent nothing") {
		t.Errorf("silent device: %v", err)
	}
}

// echoDevice answers each \r-ended request with the reply the function gives (nil = stay silent).
func echoDevice(dev net.Conn, reply func(req string) []string, seen chan<- string) {
	buf := make([]byte, 0, 256)
	b := make([]byte, 64)
	for {
		n, err := dev.Read(b)
		if err != nil {
			return
		}
		buf = append(buf, b[:n]...)
		for {
			i := strings.IndexByte(string(buf), '\r')
			if i < 0 {
				break
			}
			req := string(buf[:i])
			buf = buf[i+1:]
			if seen != nil {
				seen <- req
			}
			for _, r := range reply(req) {
				_, _ = io.WriteString(dev, r)
			}
		}
	}
}

func TestPollSendsOneRequestPerAskAndReadsTheReply(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 500})
	seen := make(chan string, 16)
	go echoDevice(dev, func(req string) []string {
		switch req {
		case "W":
			return []string{"ST,GS,+0012.345,kg\r\n"}
		case "E":
			return []string{"ERR NO STABLE WEIGHT\r\n"}
		}
		return nil
	}, seen)
	v := read(t, c,
		item(1, "ask:W\\r|field:3", pb.WireType_FLOAT64), item(2, "ask:W\\r|field:4", pb.WireType_STRING),
		item(3, "ask:E\\r|line", pb.WireType_FLOAT64), item(4, "ask:W\\r|when:^XX|line", pb.WireType_STRING))
	if f, _ := drv.FromValue(v[0]); v[0].Quality != drv.QualityGood || f != 12.345 {
		t.Errorf("weight: %v", v[0])
	}
	if s, _ := drv.FromValue(v[1]); s != "kg" {
		t.Errorf("unit: %v", v[1])
	}
	if v[2].Quality != drv.QualityBad || v[3].Quality != drv.QualityBad {
		t.Errorf("no number / when mismatch must be bad: %v %v", v[2], v[3])
	}
	close(seen)
	var asks []string
	for r := range seen {
		asks = append(asks, r)
	}
	if !eq(asks, "W", "E") {
		t.Errorf("requests sent: %q (tags sharing an ask share one request)", asks)
	}
}

func TestPollNoAnswerFailsTheLinkInWords(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 100})
	go echoDevice(dev, func(string) []string { return nil }, nil)
	_, err := c.Read(context.Background(), []*pb.Item{item(1, "ask:W\\r|line", pb.WireType_STRING)})
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("silent device: %v", err)
	}
	if _, err := c.Identity(context.Background()); err != nil {
		t.Errorf("no health check set: the open line is the identity: %v", err)
	}
}

func TestIdentityNeedsAReplyWhenAHealthCheckIsSet(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 200, PingRequest: `T\r`})
	go echoDevice(dev, func(req string) []string { return []string{"T=23.5C\r\n"} }, nil)
	id, err := c.Identity(context.Background())
	if err != nil || !strings.Contains(id, "T=23.5C") {
		t.Errorf("identity: %q %v", id, err)
	}
	c2, dev2 := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 100, PingRequest: `T\r`})
	go echoDevice(dev2, func(string) []string { return nil }, nil)
	if _, err := c2.Identity(context.Background()); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("a silent device: %v", err)
	}
}

func write(c *conn, addr string, w pb.WireType, v *pb.Value) (*pb.WriteStatus, error) {
	it := item(9, addr, w)
	v.ItemId = 9
	r, err := c.Write(context.Background(), []*pb.WriteItem{{Item: it, Value: v}})
	if err != nil {
		return nil, err
	}
	return r[0], nil
}

func TestWriteSendsTheTemplateWaitsForTheAckAndReadsBackWhatWasSent(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x", Mode: "poll", TimeoutMs: 300})
	seen := make(chan string, 8)
	go echoDevice(dev, func(req string) []string {
		if strings.HasPrefix(req, "SP ") {
			return []string{"CHATTER\r\n", "OK " + strings.Replace(req, " ", "=", 1) + "\r\n"}
		}
		return nil
	}, seen)
	addr := "send:SP {value}\\r|init:0|expect:^OK SP|^OK"
	if v := read(t, c, item(9, addr, pb.WireType_INT32))[0]; v.Quality != drv.QualityGood || v.GetI() != 0 {
		t.Errorf("before any write the init text is read: %v", v)
	}
	st, err := write(c, "send:SP {value}\\r|init:0|expect:^OK SP=", pb.WireType_INT32, &pb.Value{V: &pb.Value_I{I: 42}})
	if err != nil || !st.Ok {
		t.Fatalf("write: %v %v", st, err)
	}
	if got := <-seen; got != "SP 42" {
		t.Errorf("sent %q", got)
	}
	if v := read(t, c, item(9, "send:SP {value}\\r|init:0|expect:^OK SP=", pb.WireType_INT32))[0]; v.GetI() != 42 {
		t.Errorf("read back: %v", v)
	}
	// no acknowledgement: the write is refused, and the read-back keeps the last value that was acknowledged
	st, err = write(c, "send:NOPE {value}\\r|expect:^OK", pb.WireType_INT32, &pb.Value{V: &pb.Value_I{I: 1}})
	if err != nil || st.Ok || !strings.Contains(st.Error, "acknowledge") {
		t.Errorf("unacknowledged write: %v %v", st, err)
	}
	if st, _ := write(c, "line", pb.WireType_STRING, &pb.Value{V: &pb.Value_S{S: "x"}}); st.Ok || !strings.Contains(st.Error, "read only") {
		t.Errorf("a read point is not writable: %v", st)
	}
	if st, _ := write(c, "send:NAME {value}\\r", pb.WireType_STRING, &pb.Value{V: &pb.Value_S{S: "a\r\nb"}}); st.Ok {
		t.Errorf("a value with control characters must not be sent: %v", st)
	}
}

func TestLineEndingIsReportedByTheWatcher(t *testing.T) {
	c, dev := rig(t, Config{SerialPort: "x"})
	_ = dev.Close()
	select {
	case err := <-c.Failed():
		if !strings.Contains(err.Error(), "closed the connection") {
			t.Errorf("reason: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the end of the line was not noticed")
	}
	if _, err := c.Read(context.Background(), []*pb.Item{item(1, "line", pb.WireType_STRING)}); err == nil {
		t.Error("a read on a dead line must fail so the host redials")
	}
}
