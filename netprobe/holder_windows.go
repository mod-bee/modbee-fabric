// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// asksAll: SendARP gives the first answer only.
const asksAll = false

var (
	iphlp         = windows.NewLazySystemDLL("iphlpapi.dll")
	sendARP       = iphlp.NewProc("SendARP")
	getIpNetTable = iphlp.NewProc("GetIpNetTable")
)

// row is a MIB_IPNETROW.
type row struct {
	index, length uint32
	mac           [8]byte
	addr          [4]byte
	kind          uint32
}

// Neighbours are the devices this computer remembers on its own networks, with nothing sent.
func Neighbours() ([]Neighbour, error) {
	size := uint32(16 << 10)
	for {
		buf := make([]uint32, size/4+1)
		size = uint32(len(buf) * 4)
		r, _, _ := getIpNetTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0)
		switch windows.Errno(r) {
		case windows.ERROR_INSUFFICIENT_BUFFER:
			continue
		case windows.ERROR_NO_DATA:
			return nil, nil
		case 0:
		default:
			return nil, windows.Errno(r)
		}
		var out []Neighbour
		for _, x := range unsafe.Slice((*row)(unsafe.Pointer(&buf[1])), buf[0]) {
			// Kinds 3 and 4: learnt, and set by hand.
			if x.length == 6 && x.kind >= 3 && x.addr[0] < 224 {
				out = append(out, Neighbour{Addr: netip.AddrFrom4(x.addr), MAC: append(net.HardwareAddr(nil), x.mac[:6]...)})
			}
		}
		return out, nil
	}
}

func askWire(ctx context.Context, _ Adapter, from, to netip.Addr, _ time.Duration) ([]net.HardwareAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, t := from.As4(), to.As4()
	var mac [8]byte
	size := uint32(len(mac))
	r, _, _ := sendARP.Call(uintptr(binary.LittleEndian.Uint32(t[:])), uintptr(binary.LittleEndian.Uint32(f[:])), uintptr(unsafe.Pointer(&mac[0])), uintptr(unsafe.Pointer(&size)))
	switch windows.Errno(r) {
	case 0:
		return []net.HardwareAddr{append(net.HardwareAddr(nil), mac[:min(size, 6)]...)}, nil
	case windows.ERROR_BAD_NET_NAME, windows.ERROR_GEN_FAILURE, windows.ERROR_NOT_FOUND:
		return nil, nil
	}
	return nil, windows.Errno(r)
}

func holder(ctx context.Context, a Adapter, from, to netip.Addr) (net.HardwareAddr, error) {
	macs, err := askWire(ctx, a, from, to, 0)
	if len(macs) == 0 {
		return nil, err
	}
	return macs[0], nil
}
