// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type kind int

const (
	kindSeen   kind = iota // seen: the devices heard on the wire
	kindOnline             // ping/<address>/online
	kindTook               // ping/<address>/ms
	kindOpen               // port/<address>:<port>/open
	kindHolder             // holder/<address>: the hardware address of who has it
)

type address struct {
	kind kind
	addr netip.Addr
	port uint16
}

func (a address) String() string {
	switch a.kind {
	case kindOnline:
		return "ping/" + a.addr.String() + "/online"
	case kindTook:
		return "ping/" + a.addr.String() + "/ms"
	case kindOpen:
		return "port/" + netip.AddrPortFrom(a.addr, a.port).String() + "/open"
	case kindHolder:
		return "holder/" + a.addr.String()
	default:
		return "seen"
	}
}

func (a address) wireType() pb.WireType {
	switch a.kind {
	case kindOnline, kindOpen:
		return pb.WireType_BOOL
	case kindTook:
		return pb.WireType_FLOAT64
	default:
		return pb.WireType_STRING
	}
}

func device(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	return a, err == nil && a.Is4()
}

// addressOf reads an address, or says how one is written.
func addressOf(s string) (address, error) {
	s = strings.TrimSpace(s)
	if s == "seen" {
		return address{kind: kindSeen}, nil
	}
	what, rest, _ := strings.Cut(s, "/")
	of, point, _ := strings.Cut(rest, "/")
	switch what {
	case "ping":
		if a, ok := device(of); ok && point == "online" {
			return address{kind: kindOnline, addr: a}, nil
		} else if ok && point == "ms" {
			return address{kind: kindTook, addr: a}, nil
		}
	case "port":
		host, port, _ := strings.Cut(of, ":")
		a, ok := device(host)
		n, err := strconv.ParseUint(port, 10, 16)
		// A port is written one way only, so that one port is one point.
		if ok && err == nil && n > 0 && strconv.FormatUint(n, 10) == port && point == "open" {
			return address{kind: kindOpen, addr: a, port: uint16(n)}, nil
		}
	case "holder":
		if a, ok := device(rest); ok {
			return address{kind: kindHolder, addr: a}, nil
		}
	}
	return address{}, fmt.Errorf("%q is not a point of a network watch: ping/192.168.1.10/online, ping/192.168.1.10/ms, port/192.168.1.10:502/open, holder/192.168.1.10 or seen", s)
}
