// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
)

// sum is the internet checksum of what it is given, one after the other.
func sum(parts ...[]byte) uint16 {
	var s uint32
	for _, p := range parts {
		for i := 0; i < len(p); i += 2 {
			if i+1 == len(p) {
				s += uint32(p[i]) << 8
			} else {
				s += uint32(binary.BigEndian.Uint16(p[i:]))
			}
		}
	}
	for s > 0xffff {
		s = s>>16 + s&0xffff
	}
	return ^uint16(s)
}

// summed is a packet with its sums made, as a computer sends it.
func summed(proto byte, from, to netip.Addr, body []byte) []byte {
	p := packet(proto, from, to, 0, slices.Clone(body))
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	binary.BigEndian.PutUint16(p[10:], 0)
	binary.BigEndian.PutUint16(p[10:], sum(p[:20]))
	b := p[20:]
	pseudo := binary.BigEndian.AppendUint16([]byte{0, proto}, uint16(len(b)))
	switch proto {
	case protoTCP:
		binary.BigEndian.PutUint16(b[16:], sum(p[12:20], pseudo, b))
	case protoUDP:
		binary.BigEndian.PutUint16(b[6:], sum(p[12:20], pseudo, b))
	case protoICMP:
		binary.BigEndian.PutUint16(b[2:], sum(b))
	}
	return p
}

// right says whether every sum of a packet is.
func right(p []byte) bool {
	b := p[20:]
	pseudo := binary.BigEndian.AppendUint16([]byte{0, p[9]}, uint16(len(b)))
	if sum(p[:20]) != 0 {
		return false
	}
	if p[9] == protoICMP {
		return sum(b) == 0
	}
	return sum(p[12:20], pseudo, b) == 0
}

func TestANetworkIsShownAtOtherAddresses(t *testing.T) {
	at, far := netip.MustParsePrefix("10.20.6.0/23"), netip.MustParsePrefix("192.168.0.0/23")
	w := &wire{}
	m := newMoved(w, at, far)
	here, shown, there := netip.MustParseAddr("100.64.0.2"), netip.MustParseAddr("10.20.7.77"), netip.MustParseAddr("192.168.1.77")
	for range 2000 {
		tcp, udp := segment(0x10), datagram(uint16(rand.Uint32()), 161)
		for range rand.IntN(9) {
			tcp, udp = append(tcp, byte(rand.Uint32())), append(udp, byte(rand.Uint32()))
		}
		for proto, body := range map[byte][]byte{protoTCP: tcp, protoUDP: udp, protoICMP: {8, 0, 0, 0, 1, 2, 3, 4}} {
			out := summed(proto, here, shown, body)
			move(out, toward, m.at, m.far, m.mask)
			if got := netip.AddrFrom4([4]byte(out[16:20])); got != there || !right(out) {
				t.Fatalf("protocol %d goes to %s, its sums right: %v", proto, got, right(out))
			}
			back := summed(proto, there, here, body)
			if _, err := m.Write([][]byte{back}, 0); err != nil {
				t.Fatal(err)
			}
			if got := netip.AddrFrom4([4]byte(back[12:16])); got != shown || !right(back) {
				t.Fatalf("protocol %d comes from %s, its sums right: %v", proto, got, right(back))
			}
		}
	}
	// Another network's stays as it is, and a datagram without a sum gets none.
	other := summed(protoTCP, here, netip.MustParseAddr("10.20.8.1"), segment(0))
	before := slices.Clone(other)
	move(other, toward, m.at, m.far, m.mask)
	if !slices.Equal(other, before) {
		t.Error("a packet for another network was changed")
	}
	bare := summed(protoUDP, here, shown, datagram(1, 2))
	bare[26], bare[27] = 0, 0
	move(bare, toward, m.at, m.far, m.mask)
	if bare[26] != 0 || bare[27] != 0 {
		t.Error("a datagram without a sum got one")
	}
	// What the network says of a packet names it as this computer sent it.
	sent := summed(protoUDP, here, there, datagram(5, 6))
	said := summed(protoICMP, there, here, append([]byte{3, 3, 0, 0, 0, 0, 0, 0}, sent...))
	if _, err := m.Write([][]byte{said}, 0); err != nil {
		t.Fatal(err)
	}
	if got := netip.AddrFrom4([4]byte(said[20+8+16 : 20+8+20])); got != shown || sum(said[28:48]) != 0 || sum(said[:20]) != 0 {
		t.Errorf("the packet it speaks of went to %s", got)
	}
}

func TestANetworkWithTheSameNumbersIsShownElsewhere(t *testing.T) {
	c := sessionTo("203.0.113.5:51820", "192.168.1.0/24")
	c.At = netip.MustParsePrefix("10.20.7.0/24")
	pc := office()
	a, err := newAdapter(c, pc)
	if err != nil {
		t.Fatal(err)
	}
	if to := pc.to(); !slices.Contains(to, "10.20.7.0/24") || slices.Contains(to, "192.168.1.0/25") {
		t.Errorf("routed: %v", to)
	}
	a.Close()
	for _, at := range []string{"10.20.7.0/25", "10.20.7.1/24", "127.0.0.0/24", "224.0.0.0/24"} {
		c.At = netip.MustParsePrefix(at)
		if _, err := newAdapter(c, office()); err == nil {
			t.Errorf("shown at %s", at)
		}
	}
	c.At = netip.MustParsePrefix("192.168.1.0/24")
	var o *OverlapError
	if _, err := newAdapter(c, office()); !errors.As(err, &o) {
		t.Errorf("shown at the computer's own network: %v", err)
	}
}
