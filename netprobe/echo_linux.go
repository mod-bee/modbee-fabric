// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// pollStep is how often a wait looks whether it was called off.
const pollStep = 200 * time.Millisecond

// socket is an ICMP socket: the kind Linux gives an ordinary program where ping_group_range allows it, else the raw one
// that takes CAP_NET_RAW.
func socket() (fd int, raw bool, err error) {
	if fd, err = unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.IPPROTO_ICMP); err == nil {
		return fd, false, nil
	}
	if fd, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.IPPROTO_ICMP); err == nil {
		return fd, true, nil
	}
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		err = ErrNotAllowed
	}
	return -1, false, err
}

func echo(ctx context.Context, to netip.Addr, hops int, wait time.Duration) (Echoed, error) {
	fd, raw, err := socket()
	if err != nil {
		return Echoed{}, err
	}
	defer unix.Close(fd)
	// What routers say comes on the socket's error queue, with who said it.
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVERR, 1); err != nil {
		return Echoed{}, err
	}
	if hops > 0 {
		if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_TTL, hops); err != nil {
			return Echoed{}, err
		}
	}
	if err := unix.Connect(fd, &unix.SockaddrInet4{Addr: to.As4()}); err != nil {
		return refusedHere(err)
	}
	id, seq := int(rand.Uint32N(1<<16)), int(rand.Uint32N(1<<16))
	packet, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Seq: seq, Data: make([]byte, size)}}).Marshal(nil)
	if err != nil {
		return Echoed{}, err
	}
	start := time.Now()
	if err := unix.Send(fd, packet, 0); err != nil {
		return refusedHere(err)
	}
	in, side := make([]byte, 1500), make([]byte, 512)
	for {
		left := wait - time.Since(start)
		if left <= 0 {
			return Echoed{Answer: Silent, Took: wait}, nil
		}
		if err := ctx.Err(); err != nil {
			return Echoed{}, err
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, err := unix.Poll(fds, int(min(left, pollStep)/time.Millisecond)+1); err != nil && !errors.Is(err, unix.EINTR) {
			return Echoed{}, err
		} else if n <= 0 {
			continue
		}
		took := time.Since(start)
		if fds[0].Revents&unix.POLLERR != 0 {
			if _, sn, _, _, err := unix.Recvmsg(fd, in, side, unix.MSG_ERRQUEUE); err == nil {
				if e, ok := queued(side[:sn], took); ok {
					return e, nil
				}
			}
			// The error waits on the socket too: read, so that it does not wake the next wait.
			_, _ = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		}
		n, _, err := unix.Recvfrom(fd, in, 0)
		if err != nil {
			continue
		}
		b := in[:n]
		if raw {
			if len(b) < ipv4.HeaderLen || len(b) < int(b[0]&0x0f)*4 {
				continue
			}
			b = b[int(b[0]&0x0f)*4:]
		}
		m, err := icmp.ParseMessage(unix.IPPROTO_ICMP, b)
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		// An unprivileged socket has an id of its own, which the system fills in and answers by.
		if r, ok := m.Body.(*icmp.Echo); !ok || r.Seq != seq || raw && r.ID != id {
			continue
		}
		return Echoed{Answer: Replied, From: to, Took: took}, nil
	}
}

// refusedHere is the answer when this computer's own system would not send at all.
func refusedHere(err error) (Echoed, error) {
	switch {
	case errors.Is(err, unix.ENETUNREACH):
		return Echoed{Answer: NoWay}, nil
	case errors.Is(err, unix.EHOSTUNREACH):
		return Echoed{Answer: NoHost}, nil
	case errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES):
		return Echoed{Answer: Forbidden}, nil
	}
	return Echoed{}, err
}

// queued reads one entry of the error queue: struct sock_extended_err, then the address of who said it.
func queued(side []byte, took time.Duration) (Echoed, bool) {
	msgs, err := unix.ParseSocketControlMessage(side)
	if err != nil {
		return Echoed{}, false
	}
	for _, m := range msgs {
		if m.Header.Level != unix.IPPROTO_IP || m.Header.Type != unix.IP_RECVERR || len(m.Data) < 16 {
			continue
		}
		origin, kind, code := m.Data[4], m.Data[5], m.Data[6]
		if origin == unix.SO_EE_ORIGIN_LOCAL {
			e, err := refusedHere(unix.Errno(binary.NativeEndian.Uint32(m.Data)))
			e.Took = took
			return e, err == nil
		}
		if origin != unix.SO_EE_ORIGIN_ICMP {
			continue
		}
		e := Echoed{Took: took}
		if len(m.Data) >= 24 && binary.NativeEndian.Uint16(m.Data[16:]) == unix.AF_INET {
			e.From = netip.AddrFrom4([4]byte(m.Data[20:24]))
		}
		switch kind {
		case 3:
			e.Answer = unreachable(code)
		case 11:
			e.Answer = Expired
		default:
			continue
		}
		return e, true
	}
	return Echoed{}, false
}
