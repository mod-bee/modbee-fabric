// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !windows

package driver

// RSS is this process's resident set (working set on Windows), in bytes.
func RSS() uint64 { return 0 }
