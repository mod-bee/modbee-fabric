// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// freeTCP and freeUDP are ports nothing on this machine holds.
func freeTCP(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func freeUDP(t *testing.T) int {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// dial opens a connection as the host does, from its settings.
func dialLine(t *testing.T, c Config) *conn {
	t.Helper()
	b, _ := json.Marshal(c)
	cn, err := New().Dial(context.Background(), string(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cn.Close() })
	return cn.(*conn)
}

func texts(r *reports, t *testing.T, id uint32) []string {
	var out []string
	for _, rec := range r.records(t, id) {
		out = append(out, rec["text"].(string))
	}
	return out
}

func sender(t *testing.T, to int) net.Conn {
	t.Helper()
	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(to)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestUDPEachDatagramEndsItsMessages(t *testing.T) {
	port := freeUDP(t)
	c := dialLine(t, Config{Transport: "udp", ListenPort: port, BindAddress: "127.0.0.1"})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	s := sender(t, port)
	for _, d := range []string{"A1", "B2\r\nC3\r\n", "D4\r\nE5"} {
		if _, err := s.Write([]byte(d)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "five codes", func() bool { return len(r.records(t, 1)) == 5 })
	if got := strings.Join(texts(r, t, 1), " "); got != "A1 B2 C3 D4 E5" {
		t.Errorf("messages: %s (a datagram's rest is a message; nothing is carried into the next)", got)
	}
}

func TestUDPOnlyFromDropsOtherSenders(t *testing.T) {
	port := freeUDP(t)
	ours := sender(t, port)
	from := ours.LocalAddr().(*net.UDPAddr).String()
	c := dialLine(t, Config{Transport: "udp", ListenPort: port, BindAddress: "127.0.0.1", OnlyFrom: from})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	other := sender(t, port)
	_, _ = other.Write([]byte("STRANGER\r\n"))
	_, _ = ours.Write([]byte("OURS\r\n"))
	eventually(t, "our code", func() bool { return len(r.records(t, 1)) >= 1 })
	time.Sleep(100 * time.Millisecond)
	if got := texts(r, t, 1); len(got) != 1 || got[0] != "OURS" {
		t.Errorf("taken: %v (only %s)", got, from)
	}
}

func TestUDPSendGoesToTheLastSenderOrToSendTo(t *testing.T) {
	port := freeUDP(t)
	c := dialLine(t, Config{Transport: "udp", ListenPort: port, BindAddress: "127.0.0.1"})
	if st, _ := write(c, "send:BEEP\\r", pb.WireType_STRING, strValue("1")); st.Ok {
		t.Error("a send before any device sent has nowhere to go")
	}
	dev := sender(t, port)
	_, _ = dev.Write([]byte("HELLO\r\n"))
	eventually(t, "heard", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.count == 1 })
	if st, err := write(c, "send:BEEP {value}\\r", pb.WireType_STRING, strValue("1")); err != nil || !st.Ok {
		t.Fatalf("send: %v %v", st, err)
	}
	if got := readDatagram(t, dev); got != "BEEP 1\r" {
		t.Errorf("the last sender got %q", got)
	}

	fixed, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fixed.Close()
	port2 := freeUDP(t)
	c2 := dialLine(t, Config{Transport: "udp", ListenPort: port2, BindAddress: "127.0.0.1", SendTo: fixed.LocalAddr().String()})
	if st, err := write(c2, "send:BEEP {value}\\r", pb.WireType_STRING, strValue("2")); err != nil || !st.Ok {
		t.Fatalf("send to: %v %v", st, err)
	}
	_ = fixed.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, 64)
	n, _, err := fixed.ReadFrom(b)
	if err != nil || string(b[:n]) != "BEEP 2\r" {
		t.Errorf("send to got %q %v", b[:n], err)
	}
}

func readDatagram(t *testing.T, c net.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, 64)
	n, err := c.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(b[:n])
}

func strValue(s string) *pb.Value { return &pb.Value{V: &pb.Value_S{S: s}} }

func TestTCPListenTakesTheDeviceAndItsReconnect(t *testing.T) {
	port := freeTCP(t)
	c := dialLine(t, Config{Transport: "tcp-listen", ListenPort: port, BindAddress: "127.0.0.1"})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	first, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(first, "X1\r\n")
	eventually(t, "the first code", func() bool { return len(r.records(t, 1)) == 1 })
	_ = first.Close() // the reader restarts: the line waits for it, the connection does not fail

	again, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	_, _ = io.WriteString(again, "X2\r\n")
	eventually(t, "the code after the reconnect", func() bool { return len(r.records(t, 1)) == 2 })
	select {
	case err := <-c.Failed():
		t.Errorf("a device that reconnects failed the line: %v", err)
	default:
	}
	if st, err := write(c, "send:OK\\r", pb.WireType_STRING, strValue("1")); err != nil || !st.Ok {
		t.Fatalf("send to the connected device: %v %v", st, err)
	}
	_ = again.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, 16)
	if n, _ := again.Read(b); string(b[:n]) != "OK\r" {
		t.Errorf("the device got %q", b[:n])
	}
}

func TestTCPListenASecondConnectionReplacesTheFirst(t *testing.T) {
	port := freeTCP(t)
	c := dialLine(t, Config{Transport: "tcp-listen", ListenPort: port, BindAddress: "127.0.0.1"})
	r := subscribe(t, c, 60_000, item(1, "scan", pb.WireType_JSON))
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	old, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	_, _ = io.WriteString(old, "A1\r\nHALF")
	eventually(t, "the first code", func() bool { return len(r.records(t, 1)) == 1 })
	newer, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()
	_, _ = io.WriteString(newer, "B2\r\n")
	eventually(t, "the newer device's code", func() bool { return len(r.records(t, 1)) == 2 })
	if got := strings.Join(texts(r, t, 1), " "); got != "A1 B2" {
		t.Errorf("messages: %s (the old connection's unended message is dropped)", got)
	}
	_ = old.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := old.Read(make([]byte, 1)); err == nil {
		t.Error("the replaced connection is closed")
	}
}

func TestListeningLinesCheckTheirPort(t *testing.T) {
	for _, tr := range []string{"udp", "tcp-listen"} {
		if _, err := (Config{Transport: tr}).check(); err == nil || !strings.Contains(err.Error(), "port") {
			t.Errorf("%s without a port: %v", tr, err)
		}
	}
	port := freeTCP(t)
	dialLine(t, Config{Transport: "tcp-listen", ListenPort: port, BindAddress: "127.0.0.1"})
	b, _ := json.Marshal(Config{Transport: "tcp-listen", ListenPort: port, BindAddress: "127.0.0.1"})
	if _, err := New().Dial(context.Background(), string(b)); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Errorf("a port held twice: %v", err)
	}
}
