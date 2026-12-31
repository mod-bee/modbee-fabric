// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"net"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// queued is how many bytes the system holds that the other side has not acknowledged.
func queued(c *net.TCPConn) (uint64, bool) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, false
	}
	n := 0
	var ierr error
	if err := raw.Control(func(fd uintptr) { n, ierr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ) }); err != nil || ierr != nil {
		return 0, false
	}
	return uint64(n), true
}

// NetDialer is the Dialer for a library that takes only a net.Dialer: the line is watched and taken back through its
// socket. Its own close resets it.
func (d Dialer) NetDialer() *net.Dialer {
	return &net.Dialer{Control: func(network, _ string, raw syscall.RawConn) error {
		if len(network) < 3 || network[:3] != "tcp" {
			return nil
		}
		l := &socketLine{raw: raw}
		if !l.do(func(fd int) error {
			return unix.SetsockoptLinger(fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1})
		}) {
			return nil
		}
		d.of.add(l)
		return nil
	}}
}

type socketLine struct {
	raw   syscall.RawConn
	taken atomic.Bool
}

func (l *socketLine) do(f func(fd int) error) bool {
	var ferr error
	err := l.raw.Control(func(fd uintptr) { ferr = f(int(fd)) })
	return err == nil && ferr == nil
}

func (l *socketLine) counts() (sent, arrived uint64, ok bool) {
	ok = l.do(func(fd int) error {
		info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
		if err != nil {
			return err
		}
		held, err := unix.IoctlGetInt(fd, unix.SIOCOUTQ)
		arrived = info.Bytes_acked
		sent = arrived + uint64(held)
		return err
	})
	return sent, arrived, ok
}

func (l *socketLine) sent() uint64 {
	n, _, _ := l.counts()
	return n
}

func (l *socketLine) arrived() (uint64, bool) {
	_, n, ok := l.counts()
	return n, ok
}

func (l *socketLine) over() bool { return l.taken.Load() || !l.do(func(int) error { return nil }) }

// takeBack drops the connection of the socket with all it holds; the library sees its line gone.
func (l *socketLine) takeBack() {
	done := l.do(func(fd int) error {
		var none unix.RawSockaddr // AF_UNSPEC
		if _, _, e := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&none)), unsafe.Sizeof(none)); e != 0 {
			return e
		}
		return nil
	})
	if done {
		l.taken.Store(true)
	}
}
