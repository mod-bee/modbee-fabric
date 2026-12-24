// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !windows

package vpn

import (
	"errors"
	"syscall"
)

// connRefused tells a machine that has nothing at a port from one that does not answer.
func connRefused(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }
