// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi        = windows.NewLazySystemDLL("iphlpapi.dll")
	icmpCreateFile  = iphlpapi.NewProc("IcmpCreateFile")
	icmpCloseHandle = iphlpapi.NewProc("IcmpCloseHandle")
	icmpSendEcho    = iphlpapi.NewProc("IcmpSendEcho")
)

// options is IP_OPTION_INFORMATION.
type options struct {
	ttl, tos, flags, size byte
	data                  uintptr
}

// The IP_STATUS values an echo ends with (ipexport.h).
const (
	ipSuccess     = 0
	ipNoNet       = 11002
	ipNoHost      = 11003
	ipNoProtocol  = 11004
	ipNoPort      = 11005
	ipTimedOut    = 11010
	ipBadRoute    = 11012
	ipExpired     = 11013
	ipBadDest     = 11018
	errNoWay      = 1231
	errHostNoWay  = 1232
	errNoAccess   = 5
	usualHops     = 128
	replyOverhead = 64
)

// echo asks the system to ping: every Windows edition lets every program do that. The call cannot be called off, so it is
// left to end by itself when its caller goes.
func echo(ctx context.Context, to netip.Addr, hops int, wait time.Duration) (Echoed, error) {
	type result struct {
		e   Echoed
		err error
	}
	out := make(chan result, 1)
	go func() {
		e, err := sendEcho(to, hops, wait)
		out <- result{e, err}
	}()
	select {
	case r := <-out:
		return r.e, r.err
	case <-ctx.Done():
		return Echoed{}, ctx.Err()
	}
}

func sendEcho(to netip.Addr, hops int, wait time.Duration) (Echoed, error) {
	h, _, err := icmpCreateFile.Call()
	if windows.Handle(h) == windows.InvalidHandle {
		return Echoed{}, err
	}
	defer icmpCloseHandle.Call(h)
	if hops <= 0 {
		hops = usualHops
	}
	o := options{ttl: byte(min(hops, 255))}
	a := to.As4()
	data := make([]byte, size)
	// ICMP_ECHO_REPLY: address, status, round trip, then the rest; room for an ICMP error's 8 bytes more.
	reply := make([]byte, replyOverhead+size+8)
	start := time.Now()
	n, _, err := icmpSendEcho.Call(h, uintptr(binary.NativeEndian.Uint32(a[:])), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&o)), uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), uintptr(max(1, wait.Milliseconds())))
	took := time.Since(start)
	status := uint32(0)
	from := netip.Addr{}
	if n > 0 {
		status = binary.NativeEndian.Uint32(reply[4:])
		from = netip.AddrFrom4([4]byte(reply[:4]))
	} else {
		var code windows.Errno
		if !errors.As(err, &code) {
			return Echoed{}, err
		}
		status = uint32(code)
	}
	if !from.IsValid() || from.IsUnspecified() {
		from = netip.Addr{}
	}
	switch status {
	case ipSuccess:
		return Echoed{Answer: Replied, From: from, Took: took}, nil
	case ipExpired:
		return Echoed{Answer: Expired, From: from, Took: took}, nil
	case ipNoHost, errHostNoWay:
		return Echoed{Answer: NoHost, From: from, Took: took}, nil
	case ipNoNet, ipNoProtocol, ipNoPort, ipBadRoute, ipBadDest, errNoWay:
		return Echoed{Answer: NoWay, From: from, Took: took}, nil
	case errNoAccess:
		return Echoed{}, ErrNotAllowed
	case ipTimedOut:
		return Echoed{Answer: Silent, Took: took}, nil
	}
	return Echoed{}, windows.Errno(status)
}
