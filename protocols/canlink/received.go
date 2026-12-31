// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canlink

import "time"

// Received is when a frame came, by the time the kernel gave it (none on an slcan adapter), as a time whose age stays
// right when the machine's clock is set afterwards: the kernel's is wall-clock time alone.
func Received(stamp time.Time) time.Time {
	now := time.Now()
	if age := now.Sub(stamp); age > 0 && age < time.Minute { // else the clock was set while the frame waited
		return now.Add(-age)
	}
	return now
}
