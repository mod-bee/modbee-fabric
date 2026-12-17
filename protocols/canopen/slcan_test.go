// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/slcan"
	"github.com/otfabric/go-canbus/virtual"
	"github.com/otfabric/go-canopen/od"

	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// slcanBridge is an slcan adapter behind a serial server: the slcan lines of a TCP connection, as frames on the
// virtual bus and back.
func slcanBridge(t *testing.T, vb *virtual.Bus) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	port, err := vb.Open()
	if err != nil {
		t.Fatal(err)
	}
	b, err := canbus.NewBus(port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var wmu sync.Mutex
		write := func(s []byte) {
			wmu.Lock()
			defer wmu.Unlock()
			_, _ = conn.Write(s)
		}
		sub, err := b.Subscribe()
		if err != nil {
			return
		}
		go func() {
			for f := range sub.Frames() {
				if line, err := slcan.AppendFrame(nil, &f); err == nil {
					write(append(line, '\r'))
				}
			}
		}()
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\r')
			if err != nil {
				return
			}
			var f canbus.Frame
			if ok, err := slcan.ParseFrame([]byte(strings.TrimSuffix(line, "\r")), &f); ok && err == nil {
				_ = b.Send(context.Background(), &f)
				write([]byte("z\r"))
				continue
			}
			write([]byte("\r")) // a command (bitrate, open, close): done
		}
	}()
	return l.Addr().String()
}

func TestCanopenThroughAnSlcanAdapter(t *testing.T) {
	vb := virtual.New(virtual.Config{Name: "canopen-slcan"})
	t.Cleanup(func() { _ = vb.Close() })
	address := slcanBridge(t, vb)
	saved := canlink.Transports
	canlink.Transports.TCP = func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", address)
	}
	t.Cleanup(func() { canlink.Transports = saved })
	dev := device(t, vb, od.Config{NodeID: 5, DeviceType: 0x191, VendorID: 0x4D2, HeartbeatMs: 100, DeviceName: "over slcan"}, nil)
	if err := dev.Start(); err != nil {
		t.Fatal(err)
	}
	c := dialGateway(t, "", `,"transport":"tcp","host":"10.0.0.5","port":4001,"bitrate":250000`)
	if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "slcan adapter at 10.0.0.5:4001") {
		t.Fatalf("identity %q, %v", id, err)
	}
	eventually(t, c, item(1, "SDO:5:0x1008/0:VISIBLE_STRING", pb.WireType_STRING), "over slcan")
	writeOK(t, c, item(1, "NMT:5", pb.WireType_STRING), "START")
	eventually(t, c, item(1, "HEARTBEAT:5", pb.WireType_STRING), "OPERATIONAL")
}
