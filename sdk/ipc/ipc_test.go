// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package ipc

import (
	"bufio"
	"os"
	"runtime"
	"strings"
	"testing"
)

// socketDir is a folder for a test's socket whose path stays short whatever $TMPDIR is: a Unix socket's path is
// limited to about 104 bytes, and t.TempDir() nests under $TMPDIR and the test's name.
func socketDir(t *testing.T) string {
	t.Helper()
	base := ""
	if runtime.GOOS != "windows" {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestAnEndpointCarriesALine(t *testing.T) {
	ep := Endpoint(socketDir(t), "probe")
	l, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		line, _ := bufio.NewReader(c).ReadString('\n')
		_, _ = c.Write([]byte(strings.ToUpper(line)))
		c.Close()
	}()
	c, err := Dial(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("hello\n"))
	got, _ := bufio.NewReader(c).ReadString('\n')
	if got != "HELLO\n" {
		t.Fatalf("got %q", got)
	}
}

func TestAStaleSocketIsReplacedAndOnlyTheOwnerMayUseIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes leave no file behind; access is the pipe's security descriptor")
	}
	ep := Endpoint(socketDir(t), "stale")
	first, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	// A killed process never removes its socket file: the next one must still be able to listen.
	if l, ok := first.(interface{ SetUnlinkOnClose(bool) }); ok {
		l.SetUnlinkOnClose(false)
	}
	first.Close()
	second, err := Listen(ep)
	if err != nil {
		t.Fatalf("listening over a stale socket: %v", err)
	}
	defer second.Close()
	st, err := os.Stat(ep)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode %o, want 600", perm)
	}
}

func TestTwoInstallsNeverShareAPipeName(t *testing.T) {
	if pipeName(`C:\ProgramData\ModBee\Gateway`, "agent") == pipeName(`D:\gw2`, "agent") {
		t.Fatal("two data dirs gave one pipe name")
	}
	if !strings.HasPrefix(pipeName(`C:\x`, "driver-modbee-modbus"), `\\.\pipe\modbee-gw-`) {
		t.Fatal("not a named pipe path")
	}
}
