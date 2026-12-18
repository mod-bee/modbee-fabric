// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import "github.com/mod-bee/modbee-fabric/sdk/pb"

// The register image of a point, for another protocol that carries Modbus tables (BeeBus): the same widths, byte and
// word orders, strings and bits a Modbus point has, big-endian unless the point says otherwise.

// RegisterWidth is how many registers one element of a register point takes.
func RegisterWidth(it *pb.Item) (int, error) { return width(Address{Table: HoldingReg}, it) }

// DecodeRegisters reads a register point's value, all of its elements, from its registers.
func DecodeRegisters(it *pb.Item, regs []uint16) (any, error) { return decodeRegs(it, regs, order{}) }

// EncodeRegisters is the registers that hold one value of a register point.
func EncodeRegisters(it *pb.Item, v any) ([]uint16, error) { return encodeRegs(it, v, order{}) }
