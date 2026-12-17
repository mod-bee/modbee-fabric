// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"context"
	"fmt"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"golang.org/x/sys/unix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An slcan adapter on a serial port: a pseudo-terminal, the adapter on its other end.
func TestAnSlcanAdapterOnASerialPort(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	a := &adapter{ReadWriteCloser: master, frames: make(chan canbus.Frame, 8)}
	go a.serve()
	port := fmt.Sprintf("/dev/pts/%d", n)
	c, err := (Protocol{}).Dial(context.Background(), `{"transport":"serial","serialPort":"`+port+`","baudRate":115200,"bitrate":250000,"timeoutMs":1000}`)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	defer master.Close()
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	if !slices.Contains(a.commands, "S5") || !slices.Contains(a.commands, "O") {
		t.Errorf("set up with %q", a.commands)
	}
	a.mu.Unlock()
	f, _ := canbus.NewStandard(0x100, []byte{0x34, 0x12})
	a.send(t, f)
	vals, err := c.Read(context.Background(), []*pb.Item{item(1, "0x100:0", pb.WireType_UINT16)})
	if err != nil || vals[0].GetU() != 0x1234 {
		t.Fatalf("read %v, %v", vals, err)
	}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(2, "0x18EF00F9:0", pb.WireType_UINT8), Value: drv.ToValue(2, uint64(9), 0)}})
	if err != nil || !st[0].GetOk() {
		t.Fatalf("write %v, %v", st, err)
	}
	select {
	case got := <-a.frames:
		if got.ID != 0x18EF00F9 || !got.IsExtended() || got.Data[0] != 9 {
			t.Errorf("sent %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing sent")
	}
}
