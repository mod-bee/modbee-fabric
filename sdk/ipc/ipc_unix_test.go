// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package ipc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Unix socket's path is limited (named pipes have no such limit).

func TestADeepDataDirectoryStillGetsItsSockets(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	ep := Endpoint(deep, "agent")
	if len(ep) > maxSocketPath {
		t.Fatalf("%s is %d bytes", ep, len(ep))
	}
	if Endpoint(deep, "agent") != ep || Endpoint(deep+"2", "agent") == ep {
		t.Fatal("one install's processes must agree on the socket, two installs never share one")
	}
	l, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(ep))
	defer l.Close()
	c, err := Dial(ep)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestASocketPathTooLongEvenSoSaysSo(t *testing.T) {
	_, err := Listen(filepath.Join(t.TempDir(), strings.Repeat("d", 120), "agent.sock"))
	if err == nil || !strings.Contains(err.Error(), "too long for a Unix socket") {
		t.Fatalf("want the too-long error, got %v", err)
	}
}
