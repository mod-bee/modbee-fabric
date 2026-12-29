// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package netprobe

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// Span is a range of IPv4 addresses, both ends in it.
type Span struct{ From, To uint32 }

// NumberOf is an IPv4 address as a number, and AddrOf the address of one.
func NumberOf(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func AddrOf(n uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], n)
	return netip.AddrFrom4(b)
}

// SpanOf is a network without its own and its broadcast address.
func SpanOf(p netip.Prefix) Span {
	from := NumberOf(p.Masked().Addr())
	to := from | uint32(1<<(32-p.Bits())-1)
	if p.Bits() <= 30 {
		from, to = from+1, to-1
	}
	return Span{from, to}
}

// ParseRanges reads networks (192.168.1.0/24), ranges (192.168.1.10-192.168.1.50 or 192.168.1.10-50) and addresses with
// commas between.
func ParseRanges(text string) ([]Span, error) {
	var out []Span
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == '\n' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		shown := part
		if r := []rune(shown); len(r) > 80 {
			shown = string(r[:80]) + "…"
		}
		wrong := fmt.Errorf("%q is not a range of IPv4 addresses: write a network (192.168.1.0/24), a first and a last address (192.168.1.10-192.168.1.50) or one address (192.168.1.64), several with commas between", shown)
		if strings.Contains(part, "/") {
			p, err := netip.ParsePrefix(part)
			if err != nil || !p.Addr().Is4() {
				return nil, wrong
			}
			out = append(out, SpanOf(p))
			continue
		}
		first, last, two := strings.Cut(strings.ReplaceAll(part, "–", "-"), "-")
		a, err := netip.ParseAddr(strings.TrimSpace(first))
		if err != nil || !a.Is4() {
			return nil, wrong
		}
		b := a
		if last = strings.TrimSpace(last); two {
			if !strings.Contains(last, ".") {
				last = a.String()[:strings.LastIndex(a.String(), ".")+1] + last
			}
			if b, err = netip.ParseAddr(last); err != nil || !b.Is4() {
				return nil, wrong
			}
			if b.Less(a) {
				return nil, fmt.Errorf("the range %q ends before it begins", shown)
			}
		}
		out = append(out, Span{NumberOf(a), NumberOf(b)})
	}
	return out, nil
}

// Addresses are those of the ranges, each once, in order, and how many there are: none are listed when that is more than
// most.
func Addresses(spans []Span, most uint64) ([]netip.Addr, uint64) {
	spans = slices.Clone(spans)
	slices.SortFunc(spans, func(a, b Span) int { return int(int64(a.From) - int64(b.From)) })
	var joined []Span
	total := uint64(0)
	for _, s := range spans {
		if n := len(joined); n > 0 && uint64(s.From) <= uint64(joined[n-1].To) {
			joined[n-1].To = max(joined[n-1].To, s.To)
			continue
		}
		joined = append(joined, s)
	}
	for _, s := range joined {
		total += uint64(s.To) - uint64(s.From) + 1
	}
	if total > most {
		return nil, total
	}
	out := make([]netip.Addr, 0, total)
	for _, s := range joined {
		for n := uint64(s.From); n <= uint64(s.To); n++ {
			if a := AddrOf(uint32(n)); !a.IsUnspecified() && !a.IsMulticast() && n != 1<<32-1 {
				out = append(out, a)
			}
		}
	}
	return out, total
}
