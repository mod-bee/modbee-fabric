// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package udsserver

import (
	"testing"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// What a row of the map may be: the platform's catalog runs the same cases.
func TestAddressCases(t *testing.T) {
	addresscases.Check(t, "uds-server", func(a string) error {
		_, err := Config{Link: canlink.Link{Interface: "can0"}, Unit: "7E0", Points: []Point{{TagID: "a", Address: a, WireType: "uint8", Bit: -1}}}.compile()
		return err
	})
}
