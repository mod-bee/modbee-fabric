// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package vpn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// linux is a computer whose routes are read and set over the kernel's route socket.
type linux struct{}

// routeOf marks the routes of a session: the kernel keeps who set each route, and this number is nobody else's.
const routeOf = 77

func thisComputer() computer { return linux{} }

func (linux) ready() error { return nil }

func (linux) tunnel() (tun.Device, int, error) {
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		return nil, 0, errors.New("this computer's kernel makes no network adapters for programs (/dev/net/tun is missing)")
	}
	t, err := tun.CreateTUN("modbee%d", MTU)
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
	if errors.Is(err, os.ErrPermission) {
		return ErrNeedsAdmin
	}
	return err
}

func (linux) address(_ tun.Device, on int, a netip.Addr) error {
	msg := make([]byte, unix.SizeofIfAddrmsg)
	msg[0], msg[1] = unix.AF_INET, 32
	binary.NativeEndian.PutUint32(msg[4:], uint32(on))
	msg = attr(attr(msg, unix.IFA_LOCAL, a.AsSlice()), unix.IFA_ADDRESS, a.AsSlice())
	if _, err := ask(unix.RTM_NEWADDR, unix.NLM_F_CREATE|unix.NLM_F_EXCL, msg); err != nil {
		return fmt.Errorf("the address %s: %w", a, rights(err))
	}
	up := make([]byte, unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(up[4:], uint32(on))
	binary.NativeEndian.PutUint32(up[8:], unix.IFF_UP)
	binary.NativeEndian.PutUint32(up[12:], unix.IFF_UP)
	if _, err := ask(unix.RTM_NEWLINK, 0, up); err != nil {
		return fmt.Errorf("starting the adapter: %w", rights(err))
	}
	return nil
}

func (linux) add(r route) error {
	_, err := ask(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_EXCL, routeMessage(r))
	if errors.Is(err, unix.EEXIST) {
		return errExists
	}
	return rights(err)
}

func (linux) remove(r route) error {
	_, err := ask(unix.RTM_DELROUTE, 0, routeMessage(r))
	return err
}

func routeMessage(r route) []byte {
	scope := byte(unix.RT_SCOPE_LINK)
	if r.via.IsValid() {
		scope = unix.RT_SCOPE_UNIVERSE
	}
	msg := []byte{unix.AF_INET, byte(r.to.Bits()), 0, 0, unix.RT_TABLE_MAIN, routeOf, scope, unix.RTN_UNICAST, 0, 0, 0, 0}
	msg = attr(msg, unix.RTA_DST, r.to.Addr().AsSlice())
	msg = attr(msg, unix.RTA_OIF, binary.NativeEndian.AppendUint32(nil, uint32(r.on)))
	if r.via.IsValid() {
		msg = attr(msg, unix.RTA_GATEWAY, r.via.AsSlice())
	}
	if r.src.IsValid() {
		msg = attr(msg, unix.RTA_PREFSRC, r.src.AsSlice())
	}
	return msg
}

func (linux) routes() ([]route, error) {
	b, err := syscall.NetlinkRIB(unix.RTM_GETROUTE, unix.AF_INET)
	if err != nil {
		return nil, err
	}
	ms, err := syscall.ParseNetlinkMessage(b)
	if err != nil {
		return nil, err
	}
	var out []route
	for _, m := range ms {
		if r, table, kind, err := readRoute(m); err == nil && table == unix.RT_TABLE_MAIN && kind == unix.RTN_UNICAST {
			out = append(out, r)
		}
	}
	return out, nil
}

func (linux) best(a netip.Addr) (route, bool, error) {
	msg := make([]byte, unix.SizeofRtMsg)
	msg[0], msg[1] = unix.AF_INET, 32
	ms, err := ask(unix.RTM_GETROUTE, 0, attr(msg, unix.RTA_DST, a.AsSlice()))
	if errors.Is(err, unix.ENETUNREACH) || errors.Is(err, unix.EHOSTUNREACH) {
		return route{}, false, nil
	}
	if err != nil {
		return route{}, false, err
	}
	for _, m := range ms {
		if m.Header.Type == unix.RTM_NEWROUTE {
			r, _, kind, err := readRoute(m)
			return r, err == nil && kind == unix.RTN_UNICAST, err
		}
	}
	return route{}, false, errors.New("the system gave no answer")
}

// readRoute reads the kernel's words for one route: the route, its table and its kind.
func readRoute(m syscall.NetlinkMessage) (r route, table uint32, kind byte, err error) {
	if m.Header.Type != unix.RTM_NEWROUTE || len(m.Data) < unix.SizeofRtMsg {
		return r, 0, 0, errors.New("not a route")
	}
	table, kind = uint32(m.Data[4]), m.Data[7]
	r.ours = m.Data[5] == routeOf
	to := netip.IPv4Unspecified()
	as, err := syscall.ParseNetlinkRouteAttr(&m)
	if err != nil {
		return r, 0, 0, err
	}
	for _, a := range as {
		switch a.Attr.Type {
		case unix.RTA_TABLE:
			table = binary.NativeEndian.Uint32(a.Value)
		case unix.RTA_DST:
			to, _ = netip.AddrFromSlice(a.Value)
		case unix.RTA_GATEWAY:
			r.via, _ = netip.AddrFromSlice(a.Value)
		case unix.RTA_OIF:
			r.on = int(binary.NativeEndian.Uint32(a.Value))
			if i, err := net.InterfaceByIndex(r.on); err == nil {
				r.name = i.Name
			}
		case unix.RTA_VIA:
			return r, 0, 0, errors.New("its gateway has an IPv6 address")
		}
	}
	r.to = netip.PrefixFrom(to, int(m.Data[1])).Masked()
	return r, table, kind, nil
}

// attr adds one attribute to a message of the route socket.
func attr(msg []byte, kind uint16, value []byte) []byte {
	msg = binary.NativeEndian.AppendUint16(msg, uint16(unix.SizeofRtAttr+len(value)))
	msg = binary.NativeEndian.AppendUint16(msg, kind)
	msg = append(msg, value...)
	for len(msg)%unix.RTA_ALIGNTO != 0 {
		msg = append(msg, 0)
	}
	return msg
}

// ask sends the kernel one request and gives what it answers before it says the request is done.
func ask(kind, flags uint16, body []byte) ([]syscall.NetlinkMessage, error) {
	s, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer unix.Close(s)
	if err := unix.Bind(s, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	req := binary.NativeEndian.AppendUint32(nil, uint32(unix.SizeofNlMsghdr+len(body)))
	req = binary.NativeEndian.AppendUint16(req, kind)
	req = binary.NativeEndian.AppendUint16(req, flags|unix.NLM_F_REQUEST|unix.NLM_F_ACK)
	req = append(binary.NativeEndian.AppendUint32(req, 1), 0, 0, 0, 0)
	if err := unix.Sendto(s, append(req, body...), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	var got []syscall.NetlinkMessage
	buf := make([]byte, 32<<10)
	for {
		n, from, err := unix.Recvfrom(s, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if k, ok := from.(*unix.SockaddrNetlink); !ok || k.Pid != 0 {
			continue
		}
		ms, err := syscall.ParseNetlinkMessage(append([]byte(nil), buf[:n]...))
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if m.Header.Type != unix.NLMSG_ERROR {
				got = append(got, m)
				continue
			}
			if len(m.Data) < 4 {
				return nil, errors.New("the system's answer is cut short")
			}
			if e := int32(binary.NativeEndian.Uint32(m.Data)); e != 0 {
				return nil, syscall.Errno(-e)
			}
			return got, nil
		}
	}
}
