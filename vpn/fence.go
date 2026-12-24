// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/binary"
	"net/netip"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

const (
	protoICMP = 1
	protoTCP  = 6
	protoUDP  = 17

	// udpAnswers is how long after this computer sent a datagram, or was let one in, the machine it went to may answer.
	udpAnswers = 3 * time.Minute
	// flowsHeld bounds the flows that are remembered; the oldest goes first.
	flowsHeld = 4096
)

// fence stands between a tunnel and the person's computer. A session is for reaching the other end, so nothing there
// reaches this computer by itself: what comes in is let through only when it is for this computer's address in the
// tunnel and answers something this computer sent. It never reaches a network this computer is on.
type fence struct {
	tun.Device
	own netip.Addr
	now func() time.Time

	mu    sync.Mutex
	flows map[flow]time.Time
}

// flow is a UDP port of this computer and the machine it sent to. That machine may answer from another port, as TFTP
// and PROFINET do.
type flow struct {
	port uint16
	to   [4]byte
}

func newFence(t tun.Device, own netip.Addr) *fence {
	return &fence{Device: t, own: own, now: time.Now, flows: map[flow]time.Time{}}
}

// Read gives WireGuard what this computer sends, and remembers whom it sent datagrams.
func (f *fence) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	n, err := f.Device.Read(bufs, sizes, offset)
	for i := range n {
		f.sent(bufs[i][offset : offset+sizes[i]])
	}
	return n, err
}

// Write gives this computer what may come in of what WireGuard received.
func (f *fence) Write(bufs [][]byte, offset int) (int, error) {
	in := make([][]byte, 0, len(bufs))
	for _, b := range bufs {
		if f.admits(b[offset:]) {
			in = append(in, b)
		}
	}
	if len(in) == 0 {
		return len(bufs), nil
	}
	if _, err := f.Device.Write(in, offset); err != nil {
		return 0, err
	}
	return len(bufs), nil
}

// split reads an IPv4 packet: its protocol, what it carries, and which fragment it is (0: the first, or the whole).
func split(p []byte) (proto byte, body []byte, fragment uint16, ok bool) {
	if len(p) < 20 || p[0]>>4 != 4 {
		return 0, nil, 0, false
	}
	hl := int(p[0]&15) * 4
	if hl < 20 || len(p) < hl {
		return 0, nil, 0, false
	}
	return p[9], p[hl:], binary.BigEndian.Uint16(p[6:]) & 0x1fff, true
}

func (f *fence) sent(p []byte) {
	proto, body, fragment, ok := split(p)
	if !ok || proto != protoUDP || fragment != 0 || len(body) < 8 {
		return
	}
	k := flow{port: binary.BigEndian.Uint16(body), to: [4]byte(p[16:20])}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if _, there := f.flows[k]; !there && len(f.flows) >= flowsHeld {
		f.forget(now)
	}
	f.flows[k] = now
}

// forget drops the flows whose time is over, and the oldest when there are none.
func (f *fence) forget(now time.Time) {
	var oldest flow
	var at time.Time
	for k, t := range f.flows {
		if now.Sub(t) > udpAnswers {
			delete(f.flows, k)
		} else if at.IsZero() || t.Before(at) {
			oldest, at = k, t
		}
	}
	if len(f.flows) >= flowsHeld {
		delete(f.flows, oldest)
	}
}

func (f *fence) admits(p []byte) bool {
	proto, body, fragment, ok := split(p)
	if !ok || netip.AddrFrom4([4]byte(p[16:20])) != f.own {
		return false
	}
	switch proto {
	case protoTCP:
		if fragment != 0 {
			// The part of a header that the first fragment left out could change what was let through.
			return fragment > 1
		}
		const syn, ack = 0x02, 0x10
		return len(body) >= 20 && body[13]&(syn|ack) != syn
	case protoUDP:
		if fragment != 0 {
			return true // of no use without its first fragment, which is looked at
		}
		if len(body) < 8 {
			return false
		}
		k := flow{port: binary.BigEndian.Uint16(body[2:]), to: [4]byte(p[12:16])}
		f.mu.Lock()
		defer f.mu.Unlock()
		now := f.now()
		if at, there := f.flows[k]; !there || now.Sub(at) > udpAnswers {
			return false
		}
		f.flows[k] = now
		return true
	case protoICMP:
		// An echo's answer, and what stops something this computer sent: out of reach, too long on its way, a bad header.
		return fragment != 0 || len(body) >= 8 && (body[0] == 0 || body[0] == 3 || body[0] == 11 || body[0] == 12)
	}
	return false
}
