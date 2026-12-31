// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux && !windows

package doip

import "syscall"

func endWhenUnheard(_, _ string, _ syscall.RawConn) error { return nil }
