// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package maker says who made a device by its hardware address: the first part of one is given out to makers, and the
// list of who has which is carried here, so a plant with no internet has it too. makers.gz is made by gen from the
// npm package oui-data (LICENSE-oui-data).
package maker

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
)

//go:generate go run ./gen

//go:embed makers.gz
var packed []byte

// The parts are given out in three sizes: 24, 28 and 36 bits. A key is the bits with the size above them.
func key(bits uint64, size int) uint64 { return uint64(size)<<40 | bits }

var list = sync.OnceValue(func() map[uint64]string {
	out := map[uint64]string{}
	z, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return out
	}
	text, _ := io.ReadAll(z)
	for line := range strings.Lines(string(text)) {
		name, parts, _ := strings.Cut(strings.TrimSpace(line), "\t")
		// A copy of its own: the whole text is not kept for the names in it.
		name = strings.Clone(name)
		for p := range strings.SplitSeq(parts, " ") {
			if bits, err := strconv.ParseUint(p, 16, 64); err == nil {
				out[key(bits, 4*len(p))] = name
			}
		}
	}
	return out
})

// Of names who made the device with this hardware address; "" where nobody is known: one made up by the device itself
// (a phone, a virtual machine) has no maker.
func Of(mac net.HardwareAddr) string {
	if len(mac) != 6 || mac[0]&2 != 0 {
		return ""
	}
	var bits uint64
	for _, b := range mac {
		bits = bits<<8 | uint64(b)
	}
	for _, size := range []int{36, 28, 24} {
		if name := list()[key(bits>>(48-size), size)]; name != "" {
			return name
		}
	}
	return ""
}
