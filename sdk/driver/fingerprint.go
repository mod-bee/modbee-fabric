// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package driver

import (
	"crypto/sha256"
	"fmt"
)

// Fingerprint is a short text that people can compare (8F3A-21C0): the same while what it is made of is the same.
func Fingerprint(b []byte) string {
	h := sha256.Sum256(b)
	return fmt.Sprintf("%X-%X", h[:2], h[2:4])
}
