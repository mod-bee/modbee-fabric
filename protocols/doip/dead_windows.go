// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package doip

import (
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// endWhenUnheard has the system end a connection when what was sent on it is not taken for so long.
func endWhenUnheard(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_TCP, windows.TCP_MAXRT, int(goneAfter/time.Second))
	})
}
