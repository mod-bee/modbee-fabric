// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package doip

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// endWhenUnheard has the system end a connection when what was sent on it is not taken for so long.
func endWhenUnheard(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(goneAfter/time.Millisecond))
	})
}
