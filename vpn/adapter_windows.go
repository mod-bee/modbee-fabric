// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/tun"
)

// win is a Windows computer: its routes and addresses are read and set through the system's IP Helper, in the store
// that a restart empties.
type win struct{}

func thisComputer() computer { return win{} }

var (
	ipHelper         = windows.NewLazySystemDLL("iphlpapi.dll")
	initAddress      = ipHelper.NewProc("InitializeUnicastIpAddressEntry")
	createAddress    = ipHelper.NewProc("CreateUnicastIpAddressEntry")
	initRoute        = ipHelper.NewProc("InitializeIpForwardEntry")
	createRoute      = ipHelper.NewProc("CreateIpForwardEntry2")
	deleteRoute      = ipHelper.NewProc("DeleteIpForwardEntry2")
	getBestRoute     = ipHelper.NewProc("GetBestRoute2")
	setInterface     = ipHelper.NewProc("SetIpInterfaceEntry")
	adaptersMade     atomic.Uint32
	infiniteLifetime = ^uint32(0)
)

// ready looks for wintun.dll where it is loaded from: this program's folder and the system's.
func (win) ready() error {
	h, err := windows.LoadLibraryEx("wintun.dll", 0, windows.LOAD_LIBRARY_SEARCH_APPLICATION_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if errors.Is(err, windows.ERROR_MOD_NOT_FOUND) {
		return ErrNoWintun
	}
	if err != nil {
		return fmt.Errorf("wintun.dll beside this program cannot be used: %w", err)
	}
	_ = windows.FreeLibrary(h)
	return nil
}

func (win) tunnel() (tun.Device, int, error) {
	t, err := tun.CreateTUN(fmt.Sprintf("ModBee VPN %d-%d", os.Getpid(), adaptersMade.Add(1)), MTU)
	if err != nil {
		return nil, 0, rights(err)
	}
	name, err := t.Name()
	if err == nil {
		var i *net.Interface
		if i, err = net.InterfaceByName(name); err == nil {
			return t, i.Index, nil
		}
	}
	_ = t.Close()
	return nil, 0, err
}

func rights(err error) error {
	if errors.Is(err, os.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return ErrNeedsAdmin
	}
	return err
}

// call calls a function of the IP Helper that takes one row and answers with an error number.
func call(f *windows.LazyProc, row unsafe.Pointer) error {
	if err := f.Find(); err != nil {
		return err
	}
	n, _, _ := f.Call(uintptr(row))
	switch e := windows.Errno(n); e {
	case windows.NO_ERROR:
		return nil
	case windows.ERROR_OBJECT_ALREADY_EXISTS:
		return errExists
	default:
		return rights(e)
	}
}

func (win) address(_ tun.Device, on int, a netip.Addr) error {
	var row windows.MibUnicastIpAddressRow
	if err := initAddress.Find(); err != nil {
		return err
	}
	_, _, _ = initAddress.Call(uintptr(unsafe.Pointer(&row)))
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.Address)) = windows.RawSockaddrInet4{Family: windows.AF_INET, Addr: a.As4()}
	row.InterfaceIndex = uint32(on)
	row.OnLinkPrefixLength = 32
	row.ValidLifetime, row.PreferredLifetime = infiniteLifetime, infiniteLifetime
	row.DadState = windows.IpDadStatePreferred
	if err := call(createAddress, unsafe.Pointer(&row)); err != nil {
		return fmt.Errorf("the address %s: %w", a, err)
	}
	i := windows.MibIpInterfaceRow{Family: windows.AF_INET, InterfaceIndex: uint32(on)}
	if err := windows.GetIpInterfaceEntry(&i); err != nil {
		return fmt.Errorf("the adapter's settings: %w", err)
	}
	i.NlMtu = MTU
	i.SitePrefixLength = 0
	if err := call(setInterface, unsafe.Pointer(&i)); err != nil {
		return fmt.Errorf("the adapter's packet size: %w", err)
	}
	return nil
}

// routeOf marks the routes of a session, by a metric nobody chooses. It decides nothing: each is the narrowest route to
// its addresses.
const routeOf = 7851

func routeRow(r route) (*windows.MibIpForwardRow2, error) {
	var row windows.MibIpForwardRow2
	if err := initRoute.Find(); err != nil {
		return nil, err
	}
	_, _, _ = initRoute.Call(uintptr(unsafe.Pointer(&row)))
	row.InterfaceIndex = uint32(r.on)
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.DestinationPrefix.Prefix)) = windows.RawSockaddrInet4{Family: windows.AF_INET, Addr: r.to.Addr().As4()}
	row.DestinationPrefix.PrefixLength = uint8(r.to.Bits())
	hop := windows.RawSockaddrInet4{Family: windows.AF_INET}
	if r.via.IsValid() {
		hop.Addr = r.via.As4()
	}
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.NextHop)) = hop
	row.Metric = routeOf
	return &row, nil
}

func (win) add(r route) error {
	row, err := routeRow(r)
	if err != nil {
		return err
	}
	return call(createRoute, unsafe.Pointer(row))
}

func (win) remove(r route) error {
	row, err := routeRow(r)
	if err != nil {
		return err
	}
	return call(deleteRoute, unsafe.Pointer(row))
}

func (win) routes() ([]route, error) {
	var t *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_INET, &t); err != nil {
		return nil, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(t))
	own := map[netip.Addr]bool{}
	if as, err := net.InterfaceAddrs(); err == nil {
		for _, a := range as {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				own[p.Addr()] = true
			}
		}
	}
	names := map[int]string{}
	if ifs, err := net.Interfaces(); err == nil {
		for _, i := range ifs {
			names[i.Index] = i.Name
		}
	}
	var out []route
	for _, row := range t.Rows() {
		r, ok := readRoute(&row)
		if !ok || r.to.IsSingleIP() && own[r.to.Addr()] {
			continue
		}
		r.name = names[r.on]
		out = append(out, r)
	}
	return out, nil
}

func readRoute(row *windows.MibIpForwardRow2) (route, bool) {
	to := (*windows.RawSockaddrInet4)(unsafe.Pointer(&row.DestinationPrefix.Prefix))
	if to.Family != windows.AF_INET || row.DestinationPrefix.PrefixLength > 32 {
		return route{}, false
	}
	r := route{to: netip.PrefixFrom(netip.AddrFrom4(to.Addr), int(row.DestinationPrefix.PrefixLength)).Masked(), on: int(row.InterfaceIndex), ours: row.Metric == routeOf}
	if hop := (*windows.RawSockaddrInet4)(unsafe.Pointer(&row.NextHop)); hop.Family == windows.AF_INET && hop.Addr != [4]byte{} {
		r.via = netip.AddrFrom4(hop.Addr)
	}
	return r, true
}

func (win) best(a netip.Addr) (route, bool, error) {
	if err := getBestRoute.Find(); err != nil {
		return route{}, false, err
	}
	to := windows.RawSockaddrInet4{Family: windows.AF_INET, Addr: a.As4()}
	var row windows.MibIpForwardRow2
	var src windows.RawSockaddrInet6
	n, _, _ := getBestRoute.Call(0, 0, 0, uintptr(unsafe.Pointer(&to)), 0, uintptr(unsafe.Pointer(&row)), uintptr(unsafe.Pointer(&src)))
	switch e := windows.Errno(n); e {
	case windows.NO_ERROR:
	case windows.ERROR_NETWORK_UNREACHABLE, windows.ERROR_HOST_UNREACHABLE, windows.ERROR_NOT_FOUND:
		return route{}, false, nil
	default:
		return route{}, false, e
	}
	r, ok := readRoute(&row)
	return r, ok && row.Loopback == 0, nil
}
