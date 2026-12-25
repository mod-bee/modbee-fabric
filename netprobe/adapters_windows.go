// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"net"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

// each calls f with every adapter Windows has, its routers with it.
func each(f func(*windows.IpAdapterAddresses)) {
	size := uint32(16 << 10)
	for range 4 {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err == nil {
			for a := first; a != nil; a = a.Next {
				f(a)
			}
		}
		return
	}
}

func speed(name string) int {
	mbit := 0
	each(func(a *windows.IpAdapterAddresses) {
		// All ones where it does not know.
		if windows.UTF16PtrToString(a.FriendlyName) == name && a.TransmitLinkSpeed != ^uint64(0) {
			mbit = int(a.TransmitLinkSpeed / 1e6)
		}
	})
	return mbit
}

func routers() map[int]netip.Addr {
	out := map[int]netip.Addr{}
	each(func(a *windows.IpAdapterAddresses) {
		for g := a.FirstGatewayAddress; g != nil; g = g.Next {
			if ip, ok := netip.AddrFromSlice(net.IP(g.Address.IP()).To4()); ok && !out[int(a.IfIndex)].IsValid() {
				out[int(a.IfIndex)] = ip
			}
		}
	})
	return out
}
