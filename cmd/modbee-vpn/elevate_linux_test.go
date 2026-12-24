// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestTheProgramIsCopiedOutOfWhereRootCannotRead(t *testing.T) {
	own := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", own)
	from := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(from, []byte("the program"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, copied := range []bool{false, true} {
		dir, run, err := workplaceFor(from, copied)
		if err != nil {
			t.Fatal(err)
		}
		if i, err := os.Stat(dir); err != nil || i.Mode().Perm() != 0o700 || filepath.Dir(dir) != own {
			t.Errorf("the folder %s: %v %v", dir, i.Mode(), err)
		}
		if !copied && run != from || copied && filepath.Dir(run) != dir {
			t.Errorf("copied %v: the program to start is %s", copied, run)
		}
		if b, err := os.ReadFile(run); err != nil || !bytes.Equal(b, []byte("the program")) {
			t.Errorf("the program: %q %v", b, err)
		}
		if i, _ := os.Stat(run); i.Mode().Perm()&0o100 == 0 {
			t.Error("the program cannot be started")
		}
	}
}
