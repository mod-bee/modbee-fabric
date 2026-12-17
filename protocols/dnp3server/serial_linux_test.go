// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package dnp3server

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/mod-bee/modbee-fabric/protocols/dnp3"
	"github.com/otfabric/go-dnp3/client"
)

// pty opens a pseudo-terminal: its master end, and the path of its serial end.
func pty(t *testing.T) (*os.File, string) {
	t.Helper()
	// Non-blocking, so that the runtime polls it and a Close ends a read in progress.
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	m := os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { _ = m.Close() })
	unlock := 0
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); e != 0 {
		t.Fatal(e)
	}
	var n uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); e != 0 {
		t.Fatal(e)
	}
	return m, fmt.Sprintf("/dev/pts/%d", n)
}

// TestSerialLine: the outstation on a serial line (a pseudo-terminal here), a master at its other end.
func TestSerialLine(t *testing.T) {
	m, line := pty(t)
	cfg := baseConfig()
	cfg.Transport, cfg.Serial = "serial", dnp3.SerialLine{Port: line, BaudRate: 19200}
	s := startServer(t, cfg, &fakeCore{})
	// The outstation opens and sets up the line on its own goroutine: a frame written before that is lost to the
	// line's setup, so the master starts once the status shows the line served.
	for end := time.Now().Add(5 * time.Second); len(s.Status().Masters) == 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	open := func(context.Context) (io.ReadWriteCloser, net.Addr, error) {
		return m, serialAddr("pty"), nil
	}
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(cctx, "serial", client.WithAddresses(1, 10), client.WithStream(open), client.WithStartup(client.Startup{}),
		client.WithResponseTimeout(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	readsPSI(t, c)
	if st := s.Status(); len(st.Masters) != 1 || st.Masters[0].Address != line {
		t.Errorf("status %+v", st)
	}
}
