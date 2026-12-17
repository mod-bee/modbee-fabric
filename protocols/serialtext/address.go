// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package serialtext is the gateway's driver for the connection type `serial`: devices that talk text (or simple framed
// messages) over an RS-232/RS-485 port, TCP (either end connecting) or UDP: scales, barcode readers, label printers.
//
// A point's address is ONE string (AddressPattern is the same grammar for the catalog's first check):
//
//	[ask:<request>|][when:<regex>|]<extractor>      a value read out of a message
//	send:<template>[|init:<text>][|expect:<regex>]  a value written ({value} in the template), read back as sent
//	modem:dtr|rts|cts|dsr|ri|dcd                    a modem line: dtr and rts written, the others read
//
// extractor: line | field:<n> | slice:<start>:<length> | regex:<pattern> | scan (each message one json record; no ask).
// `ask` and `when` end at the first `|` (a literal one is \x7C, or [|] in a regex); the last part may hold anything.
package serialtext

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// AddressPattern is the catalog's regex for a point's address (edge-contract FIELD_PROTOCOLS 'serial').
const AddressPattern = `^(?:modem:(?:dtr|rts|cts|dsr|ri|dcd)|send:[^|]+(?:\|init:[^|]*)?(?:\|expect:.+)?|(?:when:[^|]+\|)?scan|(?:ask:[^|]+\|)?(?:when:[^|]+\|)?(?:line|field:[1-9]\d{0,2}|slice:[1-9]\d{0,3}:[1-9]\d{0,3}|regex:.+))$`

var (
	fieldForm = regexp.MustCompile(`^field:([1-9]\d{0,2})$`)
	sliceForm = regexp.MustCompile(`^slice:([1-9]\d{0,3}):([1-9]\d{0,3})$`)
)

type extractKind int

const (
	extLine extractKind = iota
	extField
	extSlice
	extRegex
)

// point is a parsed address.
type point struct {
	send  bool
	scan  bool   // every message is one value: a record of it
	modem string // the modem line: dtr, rts, cts, dsr, ri or dcd ("" = a message point)
	// read
	ask    string // the request text, escapes not yet resolved ("" = send nothing)
	when   string // the regex source ("" = any message)
	whenRe *regexp.Regexp
	kind   extractKind
	n, m   int // field number; slice start and length
	re     *regexp.Regexp
	// send
	tpl    string
	init   string
	hasInt bool
	expect *regexp.Regexp
}

// modemLines are the lines a modem point names: true for an output the gateway sets.
var modemLines = map[string]bool{"dtr": true, "rts": true, "cts": false, "dsr": false, "ri": false, "dcd": false}

// onLine reports whether the point's value comes from the line's messages (not a sent value or a modem line).
func (p *point) onLine() bool { return !p.send && p.modem == "" }

// askKey groups the tags that share one request in a scan.
func (p *point) askKey() string { return p.ask }

func cut(s, prefix string) (before, rest string, ok bool) {
	if !strings.HasPrefix(s, prefix) {
		return "", s, false
	}
	b, r, found := strings.Cut(s[len(prefix):], "|")
	if !found || b == "" {
		return "", s, false
	}
	return b, r, true
}

func parseAddress(a string) (*point, error) {
	// Trimmed, as the catalog's check and every saved address are (edge-contract TagAddressSpec.pattern).
	a = strings.TrimSpace(a)
	bad := func(why string) (*point, error) {
		return nil, fmt.Errorf("%q is not a serial text address (%s); a read is [ask:request|][when:regex|]line|field:n|slice:start:length|regex:pattern, every code a reader sends is [when:regex|]scan, a write is send:template[|init:text][|expect:regex], a modem line is modem:dtr|rts|cts|dsr|ri|dcd", a, why)
	}
	if line, ok := strings.CutPrefix(a, "modem:"); ok {
		if _, known := modemLines[line]; !known {
			return bad("the modem lines are dtr, rts, cts, dsr, ri and dcd")
		}
		return &point{modem: line}, nil
	}
	if rest, ok := strings.CutPrefix(a, "send:"); ok {
		p := &point{send: true}
		var more bool
		p.tpl, rest, more = strings.Cut(rest, "|")
		if p.tpl == "" {
			return bad("the send template is empty")
		}
		if more && strings.HasPrefix(rest, "init:") {
			v, r, again := strings.Cut(rest, "|")
			p.init, p.hasInt, rest, more = strings.TrimPrefix(v, "init:"), true, r, again
		}
		if more {
			e, ok := strings.CutPrefix(rest, "expect:")
			if !ok || e == "" {
				return bad("after the template only |init:text and |expect:regex")
			}
			re, err := regexp.Compile(e)
			if err != nil {
				return bad("expect: " + err.Error())
			}
			p.expect = re
		}
		if _, err := unescape(p.tpl, encUTF8); err != nil {
			return bad(err.Error())
		}
		return p, nil
	}
	p := &point{}
	rest := a
	if v, r, ok := cut(rest, "ask:"); ok {
		p.ask, rest = v, r
		if _, err := unescape(p.ask, encUTF8); err != nil {
			return bad(err.Error())
		}
	}
	if v, r, ok := cut(rest, "when:"); ok {
		re, err := regexp.Compile(v)
		if err != nil {
			return bad("when: " + err.Error())
		}
		p.when, p.whenRe, rest = v, re, r
	}
	switch {
	case rest == "scan":
		if p.ask != "" {
			return bad("a scan point takes what the reader sends on its own: it is not asked")
		}
		p.scan = true
	case rest == "line":
		p.kind = extLine
	case fieldForm.MatchString(rest):
		p.kind = extField
		p.n, _ = strconv.Atoi(fieldForm.FindStringSubmatch(rest)[1])
	case sliceForm.MatchString(rest):
		m := sliceForm.FindStringSubmatch(rest)
		p.kind = extSlice
		p.n, _ = strconv.Atoi(m[1])
		p.m, _ = strconv.Atoi(m[2])
	case strings.HasPrefix(rest, "regex:") && len(rest) > len("regex:"):
		re, err := regexp.Compile(rest[len("regex:"):])
		if err != nil {
			return bad("regex: " + err.Error())
		}
		p.kind, p.re = extRegex, re
	default:
		return bad("the value is taken with line, field:n, slice:start:length or regex:pattern, or every message with scan")
	}
	return p, nil
}

// wireTypes the driver reads and writes.
var wireTypes = map[pb.WireType]bool{
	pb.WireType_STRING: true, pb.WireType_FLOAT64: true, pb.WireType_FLOAT32: true, pb.WireType_INT32: true,
	pb.WireType_UINT32: true, pb.WireType_INT64: true, pb.WireType_BOOL: true, pb.WireType_JSON: true,
}

func check(it *pb.Item) (*point, error) {
	p, err := parseAddress(it.GetAddress())
	if err != nil {
		return nil, err
	}
	if !wireTypes[it.GetWireType()] {
		return nil, fmt.Errorf("a serial text point is read as string, float64, float32, int32, uint32, int64, bool or (a scan) json, not %s", strings.ToLower(it.GetWireType().String()))
	}
	if p.modem != "" && it.GetWireType() != pb.WireType_BOOL {
		return nil, fmt.Errorf("a modem line is read as bool, not %s", strings.ToLower(it.GetWireType().String()))
	}
	if p.scan != (it.GetWireType() == pb.WireType_JSON) {
		if p.scan {
			return nil, fmt.Errorf("a scan point is read as json (a record of each message), not %s", strings.ToLower(it.GetWireType().String()))
		}
		return nil, errors.New("only a scan point is read as json; a value taken out of a message is string, a number or bool")
	}
	if drv.Count(it) > 1 {
		return nil, fmt.Errorf("a serial text point holds one value, not an array")
	}
	return p, nil
}
