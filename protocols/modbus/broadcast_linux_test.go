// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// bus is a serial port of the machine (a pseudo-terminal) and the wire at its other end.
func bus(t *testing.T) (string, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { _ = m.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("/dev/pts/%d", n), m
}

// A write to unit 0 of a serial line is for every device on it: it is sent once, nobody answers, and the point reads
// what was sent. What needs an answer is refused before anything is sent.
func TestAWriteToEveryDeviceOnTheLine(t *testing.T) {
	port, wire := bus(t)
	c := dialTo(t, RTU(), map[string]any{"serialPort": port, "baudRate": 115200, "parity": "none", "unitId": 1, "timeoutMs": 500, "retries": 3, "registerWrite": "read-write"})
	word := &pb.Item{ItemId: 1, Address: "0.holding-register:5", WireType: pb.WireType_UINT16, BitIndex: -1}
	coil := &pb.Item{ItemId: 2, Address: "0.coil:1", WireType: pb.WireType_BOOL, BitIndex: -1}
	bit := &pb.Item{ItemId: 3, Address: "0.holding-register:5", WireType: pb.WireType_BOOL, BitIndex: 2}
	input := &pb.Item{ItemId: 4, Address: "0.input-register:1", WireType: pb.WireType_UINT16, BitIndex: -1}
	if got := readAll(t, c, word, coil, input); fmt.Sprint(got) != "[bad bad bad]" {
		t.Fatalf("before anything was sent: %v", got)
	}
	began := time.Now()
	for _, w := range []struct {
		it *pb.Item
		v  any
	}{{word, 1234}, {coil, true}} {
		if s := writeOne(t, c, w.it, w.v); !s.GetOk() {
			t.Fatalf("%s: %s", w.it.GetAddress(), s.GetError())
		}
	}
	if took := time.Since(began); took < broadcastRest || took > 2*time.Second {
		t.Fatalf("two writes took %v: the line rests %v after each, and waits for no answer", took, broadcastRest)
	}
	if s := writeOne(t, c, bit, true); s.GetOk() || !strings.Contains(s.GetError(), "Mask Write") {
		t.Fatalf("a bit, read first: %+v", s)
	}
	if got := readAll(t, c, word, coil, input); fmt.Sprint(got) != "[1234 true bad]" {
		t.Fatalf("after: %v", got)
	}
	_ = wire.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	sent, _ := io.ReadAll(wire)
	first, second := []byte{0, 6, 0, 4, 0x04, 0xD2}, []byte{0, 5, 0, 0, 0xFF, 0}
	if !bytes.HasPrefix(sent, first) || !bytes.HasPrefix(sent[min(len(sent), len(first)+2):], second) || len(sent) != len(first)+len(second)+4 {
		t.Fatalf("on the wire: % X", sent)
	}
	if _, err := RTU().Dial(context.Background(), fmt.Sprintf(`{"serialPort":%q,"unitId":0}`, port)); err == nil {
		t.Fatal("a connection to unit 0")
	}
}

// Two writes in one request, the first sent to every device, which nobody answers, and the second called off while it
// waits for the line: the request is not one that was never sent, for the first may still act.
func TestAWriteCalledOffAfterOneThatWentIsNotNeverSent(t *testing.T) {
	port, wire := bus(t)
	c := dialTo(t, RTU(), map[string]any{"serialPort": port, "baudRate": 115200, "parity": "none", "unitId": 1, "timeoutMs": 1000, "retries": 0})
	frame := func(want ...byte) { // the next request on the wire, its checksum after it
		t.Helper()
		_ = wire.SetReadDeadline(time.Now().Add(3 * time.Second))
		got := make([]byte, len(want)+2)
		if _, err := io.ReadFull(wire, got); err != nil || !bytes.HasPrefix(got, want) {
			t.Fatalf("on the wire: % X (%v), want % X", got, err, want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrote := make(chan error, 1)
	go func() {
		_, err := c.Write(ctx, []*pb.WriteItem{
			set(&pb.Item{ItemId: 1, Address: "0.holding-register:5", WireType: pb.WireType_UINT16, BitIndex: -1}, 7.0, false),
			set(item(2, "holding-register:6", pb.WireType_UINT16), 8.0, false),
		})
		wrote <- err
	}()
	frame(0, 6, 0, 4, 0, 7)
	read := make(chan struct{})
	go func() { // it takes the line while the line rests, and holds it until its time is up
		defer close(read)
		_, _ = c.Read(context.Background(), []*pb.Item{item(3, "holding-register:1", pb.WireType_UINT16)})
	}()
	frame(1, 3, 0, 0, 0, 1)
	cancel()
	err := <-wrote
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the second write was called off while it waited: %v", err)
	}
	if reflect.TypeOf(err) == reflect.TypeOf(drv.NeverSent(err)) {
		t.Fatal("the request is told as never sent, and its first write went out")
	}
	<-read
	_ = wire.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if more, _ := io.ReadAll(wire); len(more) > 0 {
		t.Fatalf("on the wire after it was called off: % X", more)
	}
}
