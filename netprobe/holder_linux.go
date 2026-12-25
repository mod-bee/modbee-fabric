// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// asksAll: a question on the wire hears every device that answers.
const asksAll = true

// heads is the size of the kernel's neighbour message before its attributes (struct ndmsg).
const heads = 12

type known struct {
	Neighbour
	index int
	state uint16
}

func table() ([]known, error) {
	b, err := syscall.NetlinkRIB(syscall.RTM_GETNEIGH, syscall.AF_INET)
	if err != nil {
		return nil, err
	}
	ms, err := syscall.ParseNetlinkMessage(b)
	if err != nil {
		return nil, err
	}
	var out []known
	for _, m := range ms {
		if m.Header.Type != syscall.RTM_NEWNEIGH || len(m.Data) < heads {
			continue
		}
		n := known{index: int(int32(binary.NativeEndian.Uint32(m.Data[4:]))), state: binary.NativeEndian.Uint16(m.Data[8:])}
		n.Sure = n.state&(unix.NUD_REACHABLE|unix.NUD_PERMANENT) != 0
		for d := m.Data[heads:]; len(d) >= 4; {
			l := int(binary.NativeEndian.Uint16(d))
			if l < 4 || l > len(d) {
				break
			}
			switch v := d[4:l]; binary.NativeEndian.Uint16(d[2:]) {
			case unix.NDA_DST:
				n.Addr, _ = netip.AddrFromSlice(v)
			case unix.NDA_LLADDR:
				n.MAC = bytes.Clone(v)
			}
			d = d[min((l+3)&^3, len(d)):]
		}
		if n.Addr.Is4() {
			out = append(out, n)
		}
	}
	return out, nil
}

// Neighbours are the devices this computer remembers on its own networks, with nothing sent.
func Neighbours() ([]Neighbour, error) {
	all, err := table()
	var out []Neighbour
	for _, n := range all {
		if len(n.MAC) == 6 && n.state&(unix.NUD_FAILED|unix.NUD_INCOMPLETE|unix.NUD_NOARP) == 0 {
			out = append(out, n.Neighbour)
		}
	}
	return out, err
}

// holder is who the kernel found to have an address it was just made to send to. It waits until the kernel is sure: what
// it remembers of a device that is gone stands for some seconds.
func holder(ctx context.Context, a Adapter, _, to netip.Addr) (net.HardwareAddr, error) {
	for end := time.Now().Add(10 * time.Second); ; {
		all, err := table()
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(all, func(n known) bool { return n.Addr == to && n.index == a.Index })
		if i < 0 || all[i].state&unix.NUD_FAILED != 0 {
			return nil, nil
		}
		if all[i].Sure {
			return all[i].MAC, nil
		}
		if time.Now().After(end) {
			return nil, nil
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

// askWire asks everybody on the adapter's wire who has `to` and hears all who say so (needs the right to raw packets).
func askWire(ctx context.Context, a Adapter, from, to netip.Addr, wait time.Duration) ([]net.HardwareAddr, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return nil, ErrNotAllowed
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	arp := binary.NativeEndian.Uint16([]byte{unix.ETH_P_ARP >> 8, unix.ETH_P_ARP & 0xff})
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: arp, Ifindex: a.Index}); err != nil {
		return nil, err
	}
	f, t := from.As4(), to.As4()
	// Ethernet, IPv4, their address lengths, a question (RFC 826).
	q := append([]byte{0, 1, 8, 0, 6, 4, 0, 1}, a.MAC...)
	q = append(append(append(q, f[:]...), make([]byte, 6)...), t[:]...)
	all := &unix.SockaddrLinklayer{Protocol: arp, Ifindex: a.Index, Halen: 6, Addr: [8]byte{255, 255, 255, 255, 255, 255}}
	var macs []net.HardwareAddr
	buf := make([]byte, 128)
	for try := 0; try < 2 && len(macs) == 0; try++ {
		if err := unix.Sendto(fd, q, 0, all); err != nil {
			return nil, err
		}
		for end := time.Now().Add(wait); time.Now().Before(end); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			if n, err := unix.Poll(p, int(min(time.Until(end), 100*time.Millisecond)/time.Millisecond)+1); n <= 0 || err != nil {
				if err != nil && !errors.Is(err, unix.EINTR) {
					return nil, err
				}
				continue
			}
			n, _, err := unix.Recvfrom(fd, buf, unix.MSG_DONTWAIT)
			if err != nil || n < 28 || buf[7] != 2 || !bytes.Equal(buf[14:18], t[:]) {
				continue
			}
			mac := net.HardwareAddr(bytes.Clone(buf[8:14]))
			if !slices.ContainsFunc(macs, func(m net.HardwareAddr) bool { return bytes.Equal(m, mac) }) {
				macs = append(macs, mac)
			}
		}
	}
	return macs, nil
}
