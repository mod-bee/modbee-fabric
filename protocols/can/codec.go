// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"fmt"
	"slices"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func reversed(b []byte) []byte {
	out := slices.Clone(b)
	slices.Reverse(out)
	return out
}

// decode takes a point's value out of a frame's payload or a message.
func decode(p point, data []byte) (any, error) {
	switch p.wire {
	case pb.WireType_BYTES:
		if p.offset > len(data) {
			return nil, fmt.Errorf("it carries %d bytes", len(data))
		}
		return slices.Clone(data[p.offset:]), nil
	case pb.WireType_BOOL:
		if p.offset >= len(data) {
			return nil, fmt.Errorf("it carries %d bytes", len(data))
		}
		return data[p.offset]>>p.bit&1 == 1, nil
	}
	size := drv.Size(p.wire)
	if p.offset+size*p.count > len(data) {
		return nil, fmt.Errorf("it carries %d bytes", len(data))
	}
	out := make([]any, p.count)
	for i := range out {
		b := data[p.offset+i*size : p.offset+(i+1)*size]
		if p.little {
			b = reversed(b)
		}
		x, err := drv.DecodeBE(p.wire, b)
		if err != nil {
			return nil, err
		}
		out[i] = x
	}
	if p.count == 1 {
		return out[0], nil
	}
	return out, nil
}

// encode lays a written value over a payload (base, the last one; zeros past its end), at most limit bytes long.
func encode(p point, base []byte, v any, limit int) ([]byte, error) {
	if p.wire == pb.WireType_BYTES {
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("%v is not bytes", v)
		}
		out := append(slices.Clone(base[:min(p.offset, len(base))]), make([]byte, max(0, p.offset-len(base)))...)
		out = append(out, b...)
		if len(out) > limit {
			return nil, fmt.Errorf("%d bytes from byte %d do not fit in %d", len(b), p.offset, limit)
		}
		return out, nil
	}
	size := max(drv.Size(p.wire), 1)
	end := p.offset + size*p.count
	if end > limit {
		return nil, fmt.Errorf("bytes %d to %d do not fit in %d", p.offset, end-1, limit)
	}
	out := slices.Clone(base)
	if len(out) < end {
		out = append(out, make([]byte, end-len(out))...)
	}
	if p.wire == pb.WireType_BOOL {
		on, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("%v is not true or false", v)
		}
		if on {
			out[p.offset] |= 1 << p.bit
		} else {
			out[p.offset] &^= 1 << p.bit
		}
		return out, nil
	}
	elements := []any{v}
	if p.count > 1 {
		list, ok := v.([]any)
		if !ok || len(list) != p.count {
			return nil, fmt.Errorf("%d values in a row are written from a list of %d values", p.count, p.count)
		}
		elements = list
	}
	for i, e := range elements {
		b, err := drv.EncodeBE(p.wire, e)
		if err != nil {
			return nil, err
		}
		if p.little {
			b = reversed(b)
		}
		copy(out[p.offset+i*size:], b)
	}
	return out, nil
}
