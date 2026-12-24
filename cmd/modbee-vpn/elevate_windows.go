// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func hasRights() bool { return windows.GetCurrentProcessToken().IsElevated() }

// workplace makes a folder in this user's own application data, which no other ordinary user can open, and gives this
// program.
func workplace() (dir, prog string, err error) {
	if prog, err = os.Executable(); err != nil {
		return "", "", err
	}
	local, err := os.UserCacheDir()
	if err != nil {
		return "", "", err
	}
	dir, err = os.MkdirTemp(local, "modbee-vpn-")
	return dir, prog, err
}

func writeSecret(file string, secret []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(secret)
	return errors.Join(err, f.Close())
}

// readSecret reads the file the client wrote and removes.
func readSecret(file string) ([]byte, error) {
	i, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !i.Mode().IsRegular() || i.Size() != secretBytes {
		return nil, errors.New("the file with the secret is not one modbee-vpn client made")
	}
	return os.ReadFile(file)
}

// startElevated asks through the system's own prompt. Windows does not say when the process it started ends: the
// connection it makes, or the end of the wait for it, does.
func startElevated(_ context.Context, prog string, args []string) <-chan error {
	ended := make(chan error, 1)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	verb, err1 := windows.UTF16PtrFromString("runas")
	file, err2 := windows.UTF16PtrFromString(prog)
	line, err3 := windows.UTF16PtrFromString(strings.Join(quoted, " "))
	if err := errors.Join(err1, err2, err3); err != nil {
		ended <- err
		return ended
	}
	go func() {
		err := windows.ShellExecute(0, verb, file, line, nil, windows.SW_HIDE)
		switch {
		case err == nil:
			return
		case errors.Is(err, windows.ERROR_CANCELLED):
			err = failed(codeNeedsAdmin, "The request for administrator rights was refused. A network adapter needs them.")
		default:
			err = fmt.Errorf("the process for the network adapter did not start: %w", err)
		}
		ended <- err
	}()
	return ended
}
