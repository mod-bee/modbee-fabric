// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// speed is what the kernel says of a port's speed in Mbit/s (-1 and an error where it has none).
func speed(name string) int {
	b, err := os.ReadFile("/sys/class/net/" + name + "/speed")
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return max(n, 0)
}

// routers are the default routers by the port they are reached through, the preferred one of each.
func routers() map[int]netip.Addr {
	out, best := map[int]netip.Addr{}, map[int]int{}
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		gw, err := strconv.ParseUint(f[2], 16, 32)
		i, e := net.InterfaceByName(f[0])
		if err != nil || gw == 0 || e != nil {
			continue
		}
		metric, _ := strconv.Atoi(f[6])
		if m, had := best[i.Index]; had && m <= metric {
			continue
		}
		var a [4]byte
		// The kernel prints the address as this computer's own integer of its bytes.
		binary.NativeEndian.PutUint32(a[:], uint32(gw))
		out[i.Index], best[i.Index] = netip.AddrFrom4(a), metric
	}
	return out
}
