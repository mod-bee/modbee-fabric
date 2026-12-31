// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A bit of an integer point — the platform's model of a bit (an integer wire type and a bit index), whatever the
// protocol. The host does it for every driver: the driver reads and writes the whole integer; the host takes the bit
// out of a reading, and writes a bit by reading the integer, changing the bit and writing the integer back.

// IsBit: an item that is one bit of an integer (a BOOL item with a bit index is the protocol's own bit address).
func IsBit(it *pb.Item) bool {
	return it.GetBitIndex() >= 0 && it.GetWireType() != pb.WireType_BOOL
}

// whole is the item as the driver reads it: the integer, without its bit index.
func whole(it *pb.Item) *pb.Item {
	if !IsBit(it) {
		return it
	}
	w := proto.Clone(it).(*pb.Item)
	w.BitIndex = -1
	return w
}

var unsigned = map[pb.WireType]pb.WireType{pb.WireType_INT8: pb.WireType_UINT8, pb.WireType_INT16: pb.WireType_UINT16, pb.WireType_INT32: pb.WireType_UINT32, pb.WireType_INT64: pb.WireType_UINT64}

// BitsOf is the integer of a bit item to change that bit in: whole, and unsigned, so that its top bit is one like the
// others.
func BitsOf(it *pb.Item) *pb.Item {
	w := proto.Clone(it).(*pb.Item)
	w.BitIndex = -1
	if u, ok := unsigned[w.GetWireType()]; ok && w.GetOptionsJson() == "" {
		w.WireType = u
	}
	return w
}

// OnlyBit is a written value of BitsOf(it) with nothing set but the item's bit.
func OnlyBit(it *pb.Item) (any, error) { return SetBit(uint64(0), int(it.GetBitIndex()), true) }

func wholeItems(items []*pb.Item) []*pb.Item {
	out := make([]*pb.Item, len(items))
	for i, it := range items {
		out[i] = whole(it)
	}
	return out
}

// bitValues turns the readings of bit items (by item id) into their bit, in place.
func bitValues(byID map[uint32]*pb.Item, vals []*pb.Value) {
	for i, v := range vals {
		it := byID[v.GetItemId()]
		if it == nil || !IsBit(it) || v.GetV() == nil {
			continue
		}
		x, err := FromValue(v)
		if err == nil {
			var on bool
			if on, err = BitOf(x, int(it.GetBitIndex())); err == nil {
				vals[i] = &pb.Value{ItemId: v.GetItemId(), V: &pb.Value_B{B: on}, Quality: v.GetQuality(), SourceTsMs: v.GetSourceTsMs()}
				continue
			}
		}
		vals[i] = Bad(v.GetItemId(), QualityBad, v.GetSourceTsMs())
	}
}

func byItemID(items []*pb.Item) map[uint32]*pb.Item {
	m := make(map[uint32]*pb.Item, len(items))
	for _, it := range items {
		m[it.GetItemId()] = it
	}
	return m
}

func integerOf(v any) (uint64, error) {
	switch x := v.(type) {
	case int64:
		return uint64(x), nil
	case uint64:
		return x, nil
	case float64:
		return uint64(int64(x)), nil
	}
	return 0, fmt.Errorf("%v (%T) is not an integer", v, v)
}

// BitOf is bit `bit` (0 = least significant) of an integer reading.
func BitOf(v any, bit int) (bool, error) {
	n, err := integerOf(v)
	if err != nil || bit < 0 || bit > 63 {
		return false, fmt.Errorf("no bit %d of %v", bit, v)
	}
	return (n>>uint(bit))&1 == 1, nil
}

// SetBit is the integer with bit `bit` set or cleared, of the same Go type it came as.
func SetBit(v any, bit int, on bool) (any, error) {
	n, err := integerOf(v)
	if err != nil || bit < 0 || bit > 63 {
		return nil, fmt.Errorf("no bit %d of %v", bit, v)
	}
	if on {
		n |= 1 << uint(bit)
	} else {
		n &^= 1 << uint(bit)
	}
	if _, signed := v.(int64); signed {
		return int64(n), nil
	}
	return n, nil
}

// Truthy is a written value as on or off.
func Truthy(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case int64:
		return x != 0, nil
	case uint64:
		return x != 0, nil
	case float64:
		return x != 0, nil
	case string:
		switch x {
		case "true", "1":
			return true, nil
		case "false", "0":
			return false, nil
		}
	}
	return false, fmt.Errorf("a bit is on or off, not %v", v)
}
