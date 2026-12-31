// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// adapter plugs a pseudo-terminal in at path, as a USB serial adapter's name comes back with the adapter, and gives its
// other end.
func adapter(t *testing.T, path string) *os.File {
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
	_ = os.Remove(path)
	if err := os.Symlink(fmt.Sprintf("/dev/pts/%d", n), path); err != nil {
		t.Fatal(err)
	}
	return m
}

// answers sends ask until the line answers want, for at most five seconds.
func answers(t *testing.T, m *os.File, ask, want []byte) {
	t.Helper()
	var got []byte
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if _, err := m.Write(ask); err != nil {
			t.Fatal(err)
		}
		_ = m.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		buf := make([]byte, 256)
		got = got[:0]
		for {
			n, err := m.Read(buf)
			got = append(got, buf[:n]...)
			if bytes.Contains(got, want) {
				return
			}
			if err != nil {
				break
			}
		}
	}
	t.Fatalf("% X asked: % X answered, want % X", ask, got, want)
}

var (
	rtuAsk, rtuAnswer = []byte{1, 3, 0, 0, 0, 1, 0x84, 0x0A}, []byte{1, 3, 2, 0xFB, 0x50}
	unit2Ask          = []byte{2, 3, 0, 0, 0, 1, 0x84, 0x39}
	unit2Answer       = []byte{2, 3, 2, 0xFB, 0x50}
)

// The gateway is a slave on a serial line in both framings; it serves the line again when its adapter was unplugged and
// is back, one that was not there at the start, and for a unit id given to it while it runs.
func TestASerialLineIsServedAndComesBack(t *testing.T) {
	for framing, x := range map[string]struct {
		bits        int
		ask, answer []byte
	}{
		"rtu":   {8, rtuAsk, rtuAnswer},
		"ascii": {7, []byte(":010300000001FB\r\n"), []byte(":010302FB50AF\r\n")},
	} {
		t.Run(framing, func(t *testing.T) {
			s, _ := start(t, &fakeCore{}, Config{Version: 1, UnitIDs: []int{1}, Points: testMap})
			port := filepath.Join(t.TempDir(), "ttyUSB0")
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- s.ServeLine(ctx, SerialLine{Port: port, Framing: framing, BaudRate: 115200, DataBits: x.bits, Parity: "none", StopBits: 1})
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			said := func(what string) {
				t.Helper()
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
					if e := s.Status().LastError; e != nil && strings.Contains(e.Message, what) {
						return
					}
				}
				t.Fatalf("not said: %q (%+v)", what, s.Status().LastError)
			}
			said("cannot open the serial port")
			m := adapter(t, port)
			answers(t, m, x.ask, x.answer)

			_ = m.Close()
			said("serial line failed")
			m = adapter(t, port)
			answers(t, m, x.ask, x.answer)

			if framing != "rtu" {
				return
			}
			if err := s.SetConfig(Config{Version: 2, UnitIDs: []int{2}, Points: testMap}); err != nil {
				t.Fatal(err)
			}
			answers(t, m, unit2Ask, unit2Answer)
		})
	}
}
