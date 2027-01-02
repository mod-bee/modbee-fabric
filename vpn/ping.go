// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

const (
	pingTimeout = 4 * time.Second
	// pingsAtOnce bounds the pings on their way: more are dropped, as a busy router does.
	pingsAtOnce = 64
)

// ping answers a ping to a machine on the device's networks by pinging that machine; true: the packet was ICMP.
func (s *Site) ping(pkt []byte) bool {
	ip := header.IPv4(pkt)
	if ip.Protocol() != uint8(header.ICMPv4ProtocolNumber) {
		return false
	}
	hl := int(ip.HeaderLength())
	if hl < header.IPv4MinimumSize || len(pkt) < hl+8 || pkt[hl] != 8 || ip.FragmentOffset() != 0 || ip.More() {
		return true
	}
	to := ip.DestinationAddress()
	if to != s.addr {
		if _, broadcast, err := ownAddress(to); err != nil || broadcast || !s.reaches(to) || s.services != nil {
			return true
		}
	}
	select {
	case s.pings <- struct{}{}:
	default:
		return true
	}
	p := append([]byte(nil), pkt...)
	go func() {
		defer func() { <-s.pings }()
		if to == s.addr || echo(s.ctx, to, p[hl+8:]) {
			s.net.send(echoReply(p, hl))
		}
	}()
	return true
}

// echoReply turns an echo request into its answer: the same packet, the addresses the other way round.
func echoReply(p []byte, hl int) []byte {
	var src [4]byte
	copy(src[:], p[12:16])
	copy(p[12:16], p[16:20])
	copy(p[16:20], src[:])
	p[8] = 64
	p[10], p[11] = 0, 0
	binary.BigEndian.PutUint16(p[10:], ^header.IPv4(p).CalculateChecksum())
	p[hl] = 0
	p[hl+2], p[hl+3] = 0, 0
	binary.BigEndian.PutUint16(p[hl+2:], inetSum(p[hl:]))
	return p
}

func inetSum(b []byte) uint16 {
	var sum uint32
	for ; len(b) >= 2; b = b[2:] {
		sum += uint32(b[0])<<8 | uint32(b[1])
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// echo pings an address: with the socket Linux and macOS give an ordinary user, else with the system's own ping.
func echo(parent context.Context, to netip.Addr, data []byte) bool {
	ctx, cancel := context.WithTimeout(parent, pingTimeout)
	defer cancel()
	if runtime.GOOS != "windows" {
		if c, err := icmp.ListenPacket("udp4", "0.0.0.0"); err == nil {
			defer c.Close()
			stop := context.AfterFunc(ctx, func() { c.Close() })
			defer stop()
			m := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 1, Seq: 1, Data: data}}
			b, err := m.Marshal(nil)
			if err != nil {
				return false
			}
			if _, err := c.WriteTo(b, &net.UDPAddr{IP: to.AsSlice()}); err != nil {
				return false
			}
			in := make([]byte, 65536)
			for {
				n, from, err := c.ReadFrom(in)
				if err != nil {
					return false
				}
				if a, ok := from.(*net.UDPAddr); ok && a.AddrPort().Addr().Unmap() != to {
					continue
				}
				if r, err := icmp.ParseMessage(1, in[:n]); err == nil && r.Type == ipv4.ICMPTypeEchoReply {
					return true
				}
			}
		}
	}
	secs := strconv.Itoa(int(pingTimeout / time.Second))
	args := []string{"-c", "1", "-W", secs, to.String()}
	switch runtime.GOOS {
	case "windows":
		args = []string{"-n", "1", "-w", strconv.Itoa(int(pingTimeout / time.Millisecond)), to.String()}
	case "darwin":
		args = []string{"-c", "1", "-t", secs, to.String()}
	}
	return exec.CommandContext(ctx, "ping", args...).Run() == nil
}
