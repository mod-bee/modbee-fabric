// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
)

// The addresses every check must agree on: the platform's catalog runs the same ones.
func TestAddressCases(t *testing.T) {
	addresscases.Check(t, "j1939", func(a string) error {
		_, err := parse(a)
		return err
	})
}
