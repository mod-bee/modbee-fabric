//go:build !linux

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import "net"

// queued is not told by this system.
func queued(*net.TCPConn) (uint64, bool) { return 0, false }

// NetDialer is the Dialer for a library that takes only a net.Dialer: this system does not tell what its lines hold.
func (Dialer) NetDialer() *net.Dialer { return &net.Dialer{} }
