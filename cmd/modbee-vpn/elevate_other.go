// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux && !windows && !darwin

package main

import (
	"context"
	"errors"
	"os"
)

func hasRights() bool { return os.Geteuid() == 0 }

func workplace() (dir, prog string, err error) {
	return "", "", errors.New("a network adapter for the VPN is made on Linux, Windows and macOS only")
}

func startElevated(context.Context, string, []string) <-chan error {
	ended := make(chan error, 1)
	ended <- failed(codeNeedsAdmin, "This computer has no way to ask for administrator rights.")
	return ended
}
