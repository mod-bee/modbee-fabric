// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"errors"

	"golang.org/x/sys/windows"
)

// connRefused tells a machine that has nothing at a port from one that does not answer. A UDP socket hears it as a reset.
func connRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, windows.WSAECONNRESET)
}
