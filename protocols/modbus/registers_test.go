// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"slices"
	"testing"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A register point's image, for another protocol that carries Modbus tables: its width, and its value to registers
// and back, big-endian.
func TestARegisterPointsImage(t *testing.T) {
	it := item(1, "holding-register:1", pb.WireType_FLOAT32)
	w, err := RegisterWidth(it)
	if err != nil || w != 2 {
		t.Fatalf("width %d, %v; want 2", w, err)
	}
	regs, err := EncodeRegisters(it, 1.5)
	if err != nil || !slices.Equal(regs, []uint16{0x3fc0, 0x0000}) {
		t.Fatalf("registers %04x, %v; want 3fc0 0000", regs, err)
	}
	v, err := DecodeRegisters(it, regs)
	if err != nil || v != 1.5 {
		t.Fatalf("value %v (%T), %v; want 1.5", v, v, err)
	}
}
