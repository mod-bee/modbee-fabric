// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package j1939server

import (
	"testing"

	"github.com/otfabric/go-canbus/candb"

	"github.com/mod-bee/modbee-fabric/internal/addresscases"
	"github.com/mod-bee/modbee-fabric/protocols/can"
)

// What a row of the map may be: the platform's catalog runs the same cases.
func TestAddressCases(t *testing.T) {
	db, err := can.Database("VERSION \"\"\n\nBU_: E\n\nBO_ 2364540158 EEC1: 8 E\n SG_ EngSpeed : 24|16@1+ (0.125,0) [0|8031.875] \"rpm\" E\n\nBO_ 2566848766 Frame: 8 E\n SG_ Value : 0|8@1+ (1,0) [0|250] \"\" E\n")
	if err != nil {
		t.Fatal(err)
	}
	addresscases.Check(t, "j1939-server", func(a string) error { return check(a, db) })
}

func check(address string, db *candb.Database) error {
	c := &compiled{outs: map[target]*groupOut{}}
	taken := c.add(Point{Address: address, WireType: "uint8", Direction: dirReceive}, db)
	if taken == nil {
		return nil
	}
	return c.add(Point{Address: address, WireType: "uint8", Direction: dirTransmit, Send: sendCycle}, db)
}
