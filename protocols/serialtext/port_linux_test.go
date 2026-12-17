// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package serialtext

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// pty opens a pseudo-terminal pair: the device's end (the master) and the path the driver opens (the slave).
func pty(t *testing.T) (*os.File, string) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	return m, fmt.Sprintf("/dev/pts/%d", n)
}

func dial(t *testing.T, c map[string]any) (drv.Conn, error) {
	t.Helper()
	b, _ := json.Marshal(c)
	cn, err := New().Dial(context.Background(), string(b))
	if err == nil {
		t.Cleanup(func() { _ = cn.Close() })
	}
	return cn, err
}

// A port opened at a rate off the listed ones, with its settings read back, carries messages.
func TestPortCustomRateWithVerifiedSettingsCarriesMessages(t *testing.T) {
	dev, path := pty(t)
	cn, err := dial(t, map[string]any{"serialPort": path, "baudRate": 0, "customBaudRate": 1500000, "verifySettings": true})
	if err != nil {
		t.Fatal(err)
	}
	c := cn.(*conn)
	if _, err := io.WriteString(dev, "ST,GS,+0012.500,kg\r\n"); err != nil {
		t.Fatal(err)
	}
	w := item(1, "field:3", pb.WireType_FLOAT64)
	eventually(t, "the weight", func() bool { f, _ := drv.FromValue(read(t, c, w)[0]); return f == 12.5 })
}

// The port layer's refusals reach the person in words: a rate the system lacks, settings the port did not take,
// RS-485 on a port whose driver has no RS-485 mode, and DTR/DSR flow control on a port without modem lines (a
// pseudo-terminal has neither).
func TestPortRefusalsAreReportedInWords(t *testing.T) {
	_, path := pty(t)
	for name, tc := range map[string]struct {
		cfg  map[string]any
		want string
	}{
		"rate":    {map[string]any{"customBaudRate": 250000}, "cannot set 250000 baud"},
		"verify":  {map[string]any{"dataBits": 7, "parity": "even", "verifySettings": true}, "did not take its settings"},
		"rs485":   {map[string]any{"rs485": true, "rs485DelayBeforeSendMs": 2}, "refused RS-485 mode"},
		"missing": {map[string]any{"serialPort": path + "-missing"}, "does it exist"},
		"dtr-dsr": {map[string]any{"flowControl": "dtr-dsr"}, "has no modem lines to read DSR from"},
		"dtr":     {map[string]any{"dtrOnOpen": "on"}, "cannot set DTR"},
	} {
		cfg := map[string]any{"serialPort": path}
		for k, v := range tc.cfg {
			cfg[k] = v
		}
		_, err := dial(t, cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// Without the read-back, a pseudo-terminal takes 7E1 as given.
	if _, err := dial(t, map[string]any{"serialPort": path, "dataBits": 7, "parity": "even"}); err != nil {
		t.Errorf("7E1 without the read-back: %v", err)
	}
}

// A port reached through a link (udev's /dev/serial/by-id names, which follow the adapter across sockets) opens, and
// a port that goes away (the adapter unplugged: the pseudo-terminal's device end closed) fails the connection, so the
// host dials it again.
func TestPortThroughALinkAndAPortThatGoesAway(t *testing.T) {
	dev, path := pty(t)
	link := t.TempDir() + "/usb-FTDI_FT232R_A1B2C3-if00-port0"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	cn, err := dial(t, map[string]any{"serialPort": link})
	if err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()
	select {
	case err := <-cn.(*conn).Failed():
		if !strings.Contains(err.Error(), link) {
			t.Errorf("reason: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the port going away was not noticed")
	}
}

// Flow control reaches the port and is read back; a pseudo-terminal has no modem lines, so its inputs read bad and a
// write to DTR is refused in words, while the connection stays up.
func TestPortFlowControlAndModemLinesOnAPseudoTerminal(t *testing.T) {
	_, path := pty(t)
	for _, f := range []string{"none", "rts-cts", "xon-xoff"} {
		cn, err := dial(t, map[string]any{"serialPort": path, "flowControl": f, "verifySettings": true})
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		_ = cn.Close()
	}
	cn, err := dial(t, map[string]any{"serialPort": path})
	if err != nil {
		t.Fatal(err)
	}
	c := cn.(*conn)
	if c.lines == nil {
		t.Fatal("the port's modem lines did not reach the connection")
	}
	if q := read(t, c, item(1, "modem:cts", pb.WireType_BOOL))[0].Quality; q != drv.QualityBad {
		t.Errorf("CTS on a pseudo-terminal reads %d, not bad", q)
	}
	st, err := c.Write(context.Background(), []*pb.WriteItem{{Item: item(2, "modem:dtr", pb.WireType_BOOL), Value: &pb.Value{V: &pb.Value_B{B: true}}}})
	if err != nil || st[0].Ok || !strings.Contains(st[0].Error, "does the port have modem lines") {
		t.Errorf("DTR on a pseudo-terminal: %v %v", st, err)
	}
	if err := c.lineErr(); err != nil {
		t.Errorf("the connection failed: %v", err)
	}
}
