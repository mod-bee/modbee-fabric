// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func hasRights() bool { return os.Geteuid() == 0 }

// workplace makes a folder only this user can open and gives the program to start with administrator rights: this one,
// or a copy in that folder when it runs from a file system of the user's own (an AppImage is one), which even an
// administrator cannot read.
func workplace() (dir, prog string, err error) {
	if prog, err = os.Executable(); err != nil {
		return "", "", err
	}
	var st unix.Statfs_t
	return workplaceFor(prog, unix.Statfs(prog, &st) == nil && uint32(st.Type) == unix.FUSE_SUPER_MAGIC)
}

func workplaceFor(prog string, copied bool) (dir, run string, err error) {
	var st unix.Statfs_t
	var under []string
	if own := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(own) {
		under = append(under, own)
	}
	if cache, err := os.UserCacheDir(); err == nil {
		under = append(under, cache)
	}
	err = errors.New("this user has no folder of its own (XDG_RUNTIME_DIR, or a home folder)")
	for _, u := range under {
		if copied && (unix.Statfs(u, &st) != nil || uint32(st.Type) == unix.FUSE_SUPER_MAGIC || int64(st.Flags)&unix.ST_NOEXEC != 0) {
			continue
		}
		if err = os.MkdirAll(u, 0o700); err != nil {
			continue
		}
		if dir, err = os.MkdirTemp(u, "modbee-vpn-"); err != nil {
			continue
		}
		if !copied {
			return dir, prog, nil
		}
		to := filepath.Join(dir, "modbee-vpn")
		if err = copyProgram(prog, to); err == nil {
			return dir, to, nil
		}
		os.RemoveAll(dir)
	}
	return "", "", err
}

func copyProgram(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// startElevated asks through polkit's prompt.
func startElevated(ctx context.Context, prog string, args []string) <-chan error {
	ended := make(chan error, 1)
	pkexec, err := exec.LookPath("pkexec")
	if err != nil {
		ended <- failed(codeNeedsAdmin, "A network adapter needs administrator rights, and this computer has no pkexec to ask for them.")
		return ended
	}
	cmd := exec.CommandContext(ctx, pkexec, append([]string{"--disable-internal-agent", prog}, args...)...)
	var said bytes.Buffer
	cmd.Stderr = &said
	if err := cmd.Start(); err != nil {
		ended <- err
		return ended
	}
	go func() {
		err := cmd.Wait()
		var x *exec.ExitError
		switch {
		case err == nil:
		case !errors.As(err, &x):
		case x.ExitCode() == 126:
			err = failed(codeNeedsAdmin, "The request for administrator rights was refused. A network adapter needs them.")
		case x.ExitCode() == 127:
			err = failed(codeNeedsAdmin, "This computer gave no administrator rights, which a network adapter needs"+because(said.String()))
		default:
			err = fmt.Errorf("the process for the network adapter stopped%s", because(said.String()))
		}
		ended <- err
	}()
	return ended
}

func because(said string) string {
	said = strings.TrimSpace(said)
	if said == "" {
		return "."
	}
	if len(said) > 300 {
		said = said[:300]
	}
	return ": " + strings.Join(strings.Fields(said), " ")
}
