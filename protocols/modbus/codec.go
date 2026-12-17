// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"bytes"
	"fmt"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// order is a point's byte and word order (big unless it or its connection says little).
type order struct{ byteLittle, wordLittle bool }

func orderOf(it *pb.Item, conn order) order {
	o := conn
	switch it.GetByteOrder() {
	case pb.ByteOrder_BIG:
		o.byteLittle = false
	case pb.ByteOrder_LITTLE:
		o.byteLittle = true
	}
	switch it.GetWordOrder() {
	case pb.ByteOrder_BIG:
		o.wordLittle = false
	case pb.ByteOrder_LITTLE:
		o.wordLittle = true
	}
	return o
}

// regBytes turns registers into the big-endian bytes of one value: each register's two bytes (swapped when the
// byte order is little), registers in order (reversed when the word order is little).
func regBytes(regs []uint16, o order) []byte {
	n := len(regs)
	out := make([]byte, 0, 2*n)
	for i := 0; i < n; i++ {
		r := regs[i]
		if o.wordLittle {
			r = regs[n-1-i]
		}
		hi, lo := byte(r>>8), byte(r)
		if o.byteLittle {
			hi, lo = lo, hi
		}
		out = append(out, hi, lo)
	}
	return out
}

// bytesRegs is regBytes's inverse.
func bytesRegs(b []byte, o order) []uint16 {
	n := len(b) / 2
	regs := make([]uint16, n)
	for i := 0; i < n; i++ {
		hi, lo := b[2*i], b[2*i+1]
		if o.byteLittle {
			hi, lo = lo, hi
		}
		j := i
		if o.wordLittle {
			j = n - 1 - i
		}
		regs[j] = uint16(hi)<<8 | uint16(lo)
	}
	return regs
}

// decodeRegs reads an item's value from its registers (all of its elements).
func decodeRegs(it *pb.Item, regs []uint16, conn order) (any, error) {
	w, err := width(Address{Table: HoldingReg}, it)
	if err != nil {
		return nil, err
	}
	o := orderOf(it, conn)
	count := drv.Count(it)
	elems := make([]any, 0, count)
	for e := 0; e < count; e++ {
		rs := regs[e*w : (e+1)*w]
		v, err := decodeElem(it, rs, o)
		if err != nil {
			return nil, err
		}
		elems = append(elems, v)
	}
	if count == 1 {
		return elems[0], nil
	}
	return elems, nil
}

func decodeElem(it *pb.Item, rs []uint16, o order) (any, error) {
	switch it.GetWireType() {
	case pb.WireType_BOOL:
		r := rs[0]
		if bit := it.GetBitIndex(); bit >= 0 {
			return (r>>uint(bit))&1 == 1, nil
		}
		return r != 0, nil
	case pb.WireType_INT8:
		return int64(int8(regBytes(rs, o)[1])), nil
	case pb.WireType_UINT8:
		return uint64(regBytes(rs, o)[1]), nil
	case pb.WireType_STRING:
		b := regBytes(rs, order{byteLittle: o.byteLittle})[:it.GetStringLength()]
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		return string(b), nil
	case pb.WireType_BYTES:
		return regBytes(rs, order{byteLittle: o.byteLittle})[:it.GetStringLength()], nil
	}
	return drv.DecodeBE(it.GetWireType(), regBytes(rs, o))
}

// encodeRegs is the registers that hold one value of the item (a scalar; arrays are written element by element).
func encodeRegs(it *pb.Item, v any, conn order) ([]uint16, error) {
	o := orderOf(it, conn)
	switch it.GetWireType() {
	case pb.WireType_INT8, pb.WireType_UINT8:
		b, err := drv.EncodeBE(it.GetWireType(), v)
		if err != nil {
			return nil, err
		}
		return bytesRegs([]byte{0, b[0]}, o), nil
	case pb.WireType_STRING:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("a string point takes text")
		}
		if len(s) > int(it.GetStringLength()) {
			return nil, fmt.Errorf("%d characters; the point holds %d", len(s), it.GetStringLength())
		}
		b := make([]byte, ((it.GetStringLength()+1)/2)*2)
		copy(b, s)
		return bytesRegs(b, order{byteLittle: o.byteLittle}), nil
	case pb.WireType_BYTES:
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("a bytes point takes bytes")
		}
		if len(b) > int(it.GetStringLength()) {
			return nil, fmt.Errorf("%d bytes; the point holds %d", len(b), it.GetStringLength())
		}
		padded := make([]byte, ((it.GetStringLength()+1)/2)*2)
		copy(padded, b)
		return bytesRegs(padded, order{byteLittle: o.byteLittle}), nil
	case pb.WireType_BOOL:
		return nil, fmt.Errorf("a bit in a register is written by read-modify-write") // handled by the connection
	}
	b, err := drv.EncodeBE(it.GetWireType(), v)
	if err != nil {
		return nil, err
	}
	return bytesRegs(b, o), nil
}
