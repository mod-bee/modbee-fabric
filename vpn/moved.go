// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/binary"
	"net/netip"

	"golang.zx2c4.com/wireguard/tun"
)

// moved shows the machines of a network at the other end at other addresses here, each at its own place in a network of
// the same size: what this computer sends to at goes to far, and what far answers comes from at. Two sites whose networks
// have the same numbers reach each other that way.
type moved struct {
	tun.Device
	at, far, mask uint32
}

func newMoved(t tun.Device, at, far netip.Prefix) *moved {
	number := func(p netip.Prefix) uint32 { a := p.Masked().Addr().As4(); return binary.BigEndian.Uint32(a[:]) }
	return &moved{Device: t, at: number(at), far: number(far), mask: ^uint32(0) << (32 - at.Bits())}
}

// Read gives WireGuard what this computer sends, for where it is at the other end.
func (m *moved) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n, err := m.Device.Read(bufs, sizes, offset)
	for i := range n {
		move(bufs[i][offset:offset+sizes[i]], toward, m.at, m.far, m.mask)
	}
	return n, err
}

// Write gives this computer what the other end sends, from where it is shown.
func (m *moved) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		p := b[offset:]
		move(p, from, m.far, m.at, m.mask)
		// The network's word about a packet that was sent ("nobody there", "too large") carries that packet's beginning.
		if proto, body, fragment, ok := split(p); ok && proto == protoICMP && fragment == 0 && len(body) >= 28 && (body[0] == 3 || body[0] == 11 || body[0] == 12) {
			move(body[8:], toward, m.far, m.at, m.mask)
		}
	}
	return m.Device.Write(bufs, offset)
}

// Where an IPv4 header has the sender's address, and the receiver's.
const (
	from   = 12
	toward = 16
)

// move changes an address of a packet from one network to its place in another, with the sums that count it in.
func move(p []byte, where int, old, now, mask uint32) {
	proto, body, fragment, ok := split(p)
	if !ok {
		return
	}
	a := binary.BigEndian.Uint32(p[where:])
	if a&mask != old {
		return
	}
	b := now | a&^mask
	binary.BigEndian.PutUint32(p[where:], b)
	resum(p[10:12], a, b)
	if fragment != 0 {
		return
	}
	switch {
	case proto == protoTCP && len(body) >= 18:
		resum(body[16:18], a, b)
	case proto == protoUDP && len(body) >= 8 && (body[6] != 0 || body[7] != 0): // without a sum, none is made
		resum(body[6:8], a, b)
		if body[6] == 0 && body[7] == 0 {
			body[6], body[7] = 0xff, 0xff
		}
	}
}

// resum corrects an internet checksum for four bytes that changed (RFC 1624).
func resum(sum []byte, old, now uint32) {
	s := uint32(^binary.BigEndian.Uint16(sum)) + uint32(^uint16(old>>16)) + uint32(^uint16(old)) + now>>16 + now&0xffff
	for s > 0xffff {
		s = s>>16 + s&0xffff
	}
	binary.BigEndian.PutUint16(sum, ^uint16(s))
}
