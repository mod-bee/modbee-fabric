// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

// wire is an adapter whose packets the test writes and reads.
type wire struct {
	tun.Device
	out [][]byte
	in  [][]byte
}

func (w *wire) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n := 0
	for ; n < len(bufs) && len(w.out) > 0; n++ {
		sizes[n] = copy(bufs[n][offset:], w.out[0])
		w.out = w.out[1:]
	}
	return n, nil
}

func (w *wire) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		w.in = append(w.in, append([]byte(nil), b[offset:]...))
	}
	return len(bufs), nil
}

func packet(proto byte, from, to netip.Addr, fragment uint16, body []byte) []byte {
	p := make([]byte, 20, 20+len(body))
	p[0], p[9] = 0x45, proto
	binary.BigEndian.PutUint16(p[2:], uint16(20+len(body)))
	binary.BigEndian.PutUint16(p[6:], fragment)
	copy(p[12:], from.AsSlice())
	copy(p[16:], to.AsSlice())
	return append(p, body...)
}

func datagram(from, to uint16) []byte {
	b := binary.BigEndian.AppendUint16(nil, from)
	return append(binary.BigEndian.AppendUint16(b, to), 0, 8, 0, 0)
}

func segment(flags byte) []byte { b := make([]byte, 20); b[12], b[13] = 0x50, flags; return b }

func TestNothingAtTheOtherEndReachesThePersonsComputerByItself(t *testing.T) {
	plc, lan := netip.MustParseAddr("192.168.1.10"), netip.MustParseAddr("192.168.50.7")
	w := &wire{}
	f := newFence(w, personAddr)
	at := time.Unix(1e9, 0)
	f.now = func() time.Time { return at }

	// This computer asks the PLC something over UDP, from its port 40000.
	w.out = [][]byte{packet(protoUDP, personAddr, plc, 0, datagram(40000, 47808))}
	bufs, sizes := [][]byte{make([]byte, 2048), make([]byte, 2048)}, make([]int, 2)
	if n, err := f.Read(bufs, sizes, 16); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	for _, c := range []struct {
		what string
		p    []byte
		in   bool
	}{
		{"a new connection", packet(protoTCP, plc, personAddr, 0, segment(0x02)), false},
		{"a new connection with ECN", packet(protoTCP, plc, personAddr, 0, segment(0xc2)), false},
		{"the answer to this computer's own", packet(protoTCP, plc, personAddr, 0, segment(0x12)), true},
		{"what follows on it", packet(protoTCP, plc, personAddr, 0, segment(0x10)), true},
		{"a TCP header cut short", packet(protoTCP, plc, personAddr, 0x2000, segment(0x10)[:8]), false},
		{"the rest of a cut header", packet(protoTCP, plc, personAddr, 1, segment(0x02)), false},
		{"a later part of a segment", packet(protoTCP, plc, personAddr, 100, segment(0)), true},
		{"a datagram's answer", packet(protoUDP, plc, personAddr, 0, datagram(47808, 40000)), true},
		{"its answer from another port", packet(protoUDP, plc, personAddr, 0, datagram(5000, 40000)), true},
		{"a datagram to another port", packet(protoUDP, plc, personAddr, 0, datagram(47808, 137)), false},
		{"a datagram from another machine", packet(protoUDP, siteAddr, personAddr, 0, datagram(47808, 40000)), false},
		{"a ping's answer", packet(protoICMP, plc, personAddr, 0, []byte{0, 0, 0, 0, 0, 0, 0, 0}), true},
		{"a ping", packet(protoICMP, plc, personAddr, 0, []byte{8, 0, 0, 0, 0, 0, 0, 0}), false},
		{"a redirect", packet(protoICMP, plc, personAddr, 0, []byte{5, 0, 0, 0, 0, 0, 0, 0}), false},
		{"another protocol", packet(47, plc, personAddr, 0, make([]byte, 8)), false},
		{"a connection to this computer's own network", packet(protoTCP, plc, lan, 0, segment(0x10)), false},
		{"IPv6", append([]byte{0x60}, make([]byte, 60)...), false},
		{"half a packet", packet(protoTCP, plc, personAddr, 0, nil)[:12], false},
	} {
		w.in = nil
		if n, err := f.Write([][]byte{append(make([]byte, 16), c.p...)}, 16); n != 1 || err != nil {
			t.Fatal(c.what, n, err)
		}
		if (len(w.in) == 1) != c.in {
			t.Errorf("%s is let in: %v", c.what, !c.in)
		}
	}
	// A machine that goes on sending is answered for as long as it does.
	for range 3 {
		at = at.Add(udpAnswers - time.Second)
		if !f.admits(packet(protoUDP, plc, personAddr, 0, datagram(47808, 40000))) {
			t.Fatal("a stream that only comes in is cut")
		}
	}
	at = at.Add(udpAnswers + time.Second)
	if f.admits(packet(protoUDP, plc, personAddr, 0, datagram(47808, 40000))) {
		t.Error("an answer long after the question is let in")
	}
}

func TestTheFenceRemembersNoMoreFlowsThanItMay(t *testing.T) {
	f := newFence(&wire{}, personAddr)
	at := time.Unix(1e9, 0)
	f.now = func() time.Time { return at }
	for i := range flowsHeld + 10 {
		at = at.Add(time.Millisecond)
		f.sent(packet(protoUDP, personAddr, siteAddr, 0, datagram(uint16(i+1), 53)))
	}
	if len(f.flows) != flowsHeld || f.admits(packet(protoUDP, siteAddr, personAddr, 0, datagram(53, 1))) || !f.admits(packet(protoUDP, siteAddr, personAddr, 0, datagram(53, flowsHeld+10))) {
		t.Errorf("%d flows are held", len(f.flows))
	}
}
