// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package driver

import "golang.org/x/sys/windows"

// CPUTime is the CPU time this process has used, user and kernel, in milliseconds.
func CPUTime() uint64 {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &creation, &exit, &kernel, &user); err != nil {
		return 0
	}
	ticks := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) } // 100 ns each
	return (ticks(kernel) + ticks(user)) / 10_000
}
