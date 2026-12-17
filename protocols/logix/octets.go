// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// CIP carries numbers little-endian: an attribute's data and the I/O images are read and written here, element by
// element, as the item's wire type.

// decodeLE is one element of wire type w from little-endian octets.
func decodeLE(w pb.WireType, b []byte) (any, error) {
	n := drv.Size(w)
	if w == pb.WireType_BYTES {
		return slices.Clone(b), nil
	}
	if n == 0 || len(b) < n {
		return nil, fmt.Errorf("%d octets do not hold a %s", len(b), typeWord(w))
	}
	be := slices.Clone(b[:n])
	slices.Reverse(be)
	return drv.DecodeBE(w, be)
}

// encodeLE is one element of wire type w as little-endian octets, or why the value does not fit.
func encodeLE(w pb.WireType, v any) ([]byte, error) {
	if w == pb.WireType_BOOL {
		on, err := drv.Truthy(v)
		if err != nil {
			return nil, err
		}
		if on {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	}
	b, err := drv.EncodeBE(w, v)
	if err != nil {
		return nil, err
	}
	slices.Reverse(b)
	return b, nil
}

// elements are n elements of wire type w from the start of data (bytes: n octets).
func elements(w pb.WireType, data []byte, n int) (any, error) {
	if w == pb.WireType_BYTES {
		if len(data) < n {
			return nil, fmt.Errorf("%d octets, not %d", len(data), n)
		}
		return slices.Clone(data[:n]), nil
	}
	size := drv.Size(w)
	vals := make([]any, n)
	for i := range vals {
		if (i+1)*size > len(data) {
			return nil, fmt.Errorf("%d octets do not hold %d elements of %s", len(data), n, typeWord(w))
		}
		v, err := decodeLE(w, data[i*size:])
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	if n == 1 {
		return vals[0], nil
	}
	return vals, nil
}

// encodeElements is a written value — one element, or a list of n — as little-endian octets.
func encodeElements(w pb.WireType, v any, n int) ([]byte, error) {
	if w == pb.WireType_BYTES {
		b, ok := v.([]byte)
		if !ok {
			return nil, fmt.Errorf("%v is not octets", v)
		}
		if n > 1 && len(b) != n {
			return nil, fmt.Errorf("%d octets, not %d", len(b), n)
		}
		return b, nil
	}
	if n <= 1 {
		return encodeLE(w, v)
	}
	list, ok := v.([]any)
	if !ok || len(list) != n {
		return nil, fmt.Errorf("write a list of %d values", n)
	}
	var out []byte
	for _, x := range list {
		b, err := encodeLE(w, x)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// cipText is the text of an attribute: a SHORT_STRING (an octet of length) or a STRING (a UINT of length), told apart
// by the length the data has.
func cipText(b []byte) (string, error) {
	switch {
	case len(b) >= 1 && int(b[0])+1 == len(b):
		return string(b[1:]), nil
	case len(b) >= 2 && int(binary.LittleEndian.Uint16(b))+2 == len(b):
		return string(b[2:]), nil
	}
	return "", errors.New("the attribute is not a SHORT_STRING or a STRING")
}

// cipString is text as the form the attribute holds now (cur, as read): a SHORT_STRING or a STRING.
func cipString(cur []byte, s string) ([]byte, error) {
	if len(cur) >= 1 && int(cur[0])+1 == len(cur) {
		if len(s) > 255 {
			return nil, errors.New("a SHORT_STRING holds 255 characters at most")
		}
		return append([]byte{byte(len(s))}, s...), nil
	}
	if len(s) > 65535 {
		return nil, errors.New("a STRING holds 65535 characters at most")
	}
	return append(binary.LittleEndian.AppendUint16(nil, uint16(len(s))), s...), nil
}

// typeWord is a wire type by its CIP name (DINT), else its own.
func typeWord(w pb.WireType) string {
	if n, ok := typeName[w]; ok {
		return n
	}
	return w.String()
}
