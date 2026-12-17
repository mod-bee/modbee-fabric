// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"bufio"
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/slcan"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// adapter plays an slcan adapter on the other end of a pipe: it answers the setup commands, sends the frames it is
// given and keeps the ones the gateway sends.
type adapter struct {
	io.ReadWriteCloser
	mu       sync.Mutex
	commands []string
	frames   chan canbus.Frame
}

func (a *adapter) serve() {
	r := bufio.NewReader(a.ReadWriteCloser)
	for {
		line, err := r.ReadString('\r')
		if err != nil {
			return
		}
		line = strings.TrimSuffix(line, "\r")
		var f canbus.Frame
		if ok, err := slcan.ParseFrame([]byte(line), &f); ok && err == nil {
			a.frames <- f
			_, _ = a.Write([]byte("z\r"))
			continue
		}
		a.mu.Lock()
		a.commands = append(a.commands, line)
		a.mu.Unlock()
		_, _ = a.Write([]byte("\r"))
	}
}

func (a *adapter) send(t *testing.T, f canbus.Frame) {
	t.Helper()
	b, err := slcan.AppendFrame(nil, &f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write(append(b, '\r')); err != nil {
		t.Fatal(err)
	}
}

func TestAnSlcanAdapterBehindASerialServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan *adapter, 1)
	go func() {
		dev, err := l.Accept()
		if err != nil {
			return
		}
		a := &adapter{ReadWriteCloser: dev, frames: make(chan canbus.Frame, 8)}
		accepted <- a
		a.serve()
	}()
	saved := canlink.Transports
	canlink.Transports.TCP = func(ctx context.Context, address string) (net.Conn, error) {
		if address != "10.0.0.5:4001" {
			t.Errorf("dialled %s", address)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", l.Addr().String())
	}
	t.Cleanup(func() { canlink.Transports = saved })
	c, err := (Protocol{}).Dial(context.Background(), `{"transport":"tcp","host":"10.0.0.5","port":4001,"bitrate":500000,"timeoutMs":1000,"frames":"fd"}`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	a := <-accepted
	defer a.Close()
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	if !slices.Contains(a.commands, "S6") || !slices.Contains(a.commands, "O") {
		t.Errorf("set up with %q", a.commands)
	}
	a.mu.Unlock()
	if id, err := c.Identity(context.Background()); err != nil || id != "CAN FD bus through the slcan adapter at 10.0.0.5:4001" {
		t.Errorf("identity %q, %v", id, err)
	}
	f, _ := canbus.NewExtended(0x18FEF100, []byte{0xA5, 0x40, 0x1F})
	go func() {
		time.Sleep(50 * time.Millisecond)
		a.send(t, f)
	}()
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "0x18FEF100:1", pb.WireType_UINT16)})
	if err != nil || vals[0].GetU() != 8000 {
		t.Fatalf("read %v, %v", vals, err)
	}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(2, "0x300:0", pb.WireType_UINT16), Value: drv.ToValue(2, uint64(4242), 0)}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("write %v, %v", st, err)
	}
	select {
	case got := <-a.frames:
		if got.ID != 0x300 || got.Len != 2 || got.Data[0] != 0x92 || got.Data[1] != 0x10 {
			t.Errorf("sent %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing sent")
	}
	// The adapter's state record: its controller's state and error counters.
	if _, err := a.Write([]byte("sp130012\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	vals, _ = c.Read(context.Background(), []*pb.Item{item(1, "bus:state", pb.WireType_STRING), item(2, "bus:rxErrors", pb.WireType_UINT8),
		item(3, "bus:txErrors", pb.WireType_UINT8)})
	if vals[0].GetS() != "passive" || vals[1].GetU() != 130 || vals[2].GetU() != 12 {
		t.Errorf("the adapter's state: %v", vals)
	}
	// The adapter gone: the connection fails.
	_ = a.Close()
	select {
	case err := <-c.(*conn).Failed():
		if err == nil || !strings.Contains(err.Error(), "slcan adapter at 10.0.0.5:4001") {
			t.Errorf("failed with %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("not failed")
	}
}
