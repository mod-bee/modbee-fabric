// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !windows

package driver

// CPUTime is 0 where the host does not measure it.
func CPUTime() uint64 { return 0 }
