// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func hasRights() bool { return os.Geteuid() == 0 }

// workplace makes a folder only this user can open, and gives this program.
func workplace() (dir, prog string, err error) {
	if prog, err = os.Executable(); err != nil {
		return "", "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", "", err
	}
	if err = os.MkdirAll(cache, 0o700); err != nil {
		return "", "", err
	}
	dir, err = os.MkdirTemp(cache, "modbee-vpn-")
	return dir, prog, err
}

// elevateScript runs its arguments as one command, each quoted by the system itself.
const elevateScript = `on run argv
	set line to ""
	repeat with a in argv
		set line to line & quoted form of (a as text) & " "
	end repeat
	do shell script line with prompt "ModBee makes a network adapter for the VPN." with administrator privileges
end run`

// startElevated asks through the system's own prompt.
func startElevated(ctx context.Context, prog string, args []string) <-chan error {
	ended := make(chan error, 1)
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", append([]string{"-e", elevateScript, prog}, args...)...)
	var said bytes.Buffer
	cmd.Stderr = &said
	if err := cmd.Start(); err != nil {
		ended <- err
		return ended
	}
	go func() {
		err := cmd.Wait()
		text := strings.Join(strings.Fields(said.String()), " ")
		var x *exec.ExitError
		switch {
		case err == nil, !errors.As(err, &x):
		case strings.Contains(text, "(-128)"):
			err = failed(codeNeedsAdmin, "The request for administrator rights was refused. A network adapter needs them.")
		default:
			err = fmt.Errorf("the process for the network adapter stopped: %.300s", text)
		}
		ended <- err
	}()
	return ended
}
