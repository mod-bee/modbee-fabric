// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// kind is what a point is about.
type kind int

const (
	kindValue    kind = iota // event/<program>/<payload type>: the payload's value now
	kindNext                 // event/<program>/<payload type>/next: the value of the next interval
	kindActive               // program/<program>/active: an event of the program is under way
	kindEvent                // program/<program>/event: the name of the event under way
	kindSchedule             // program/<program>/schedule: the program's intervals laid out, as JSON
	kindReport               // report/<program>/<payload type>[/<resource>]: a value reported to the VTN
)

// point is one parsed address. Names are the VTN's own; in an address a / in a name is written ~1 and a ~ is ~0.
type point struct {
	kind     kind
	program  string
	payload  string // a payload or report type: PRICE, GHG, EXPORT_CAPACITY_LIMIT, USAGE, ...
	resource string // a report's resource; "" for the VEN as a whole
}

const maxName = 128 // the specification's longest name

const forms = "event/<program>/<payload type>[/next], program/<program>/active|event|schedule or report/<program>/<report type>[/<resource>]"

func unescape(s string) (string, error) {
	for i := 0; i < len(s); i++ {
		if s[i] == '~' && (i+1 >= len(s) || (s[i+1] != '0' && s[i+1] != '1')) {
			return "", fmt.Errorf("a ~ in a name is ~0 (for ~) or ~1 (for /)")
		}
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~"), nil
}

func escape(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1") }

func names(parts []string) ([]string, error) {
	out := make([]string, len(parts))
	for i, p := range parts {
		n, err := unescape(p)
		if err != nil {
			return nil, err
		}
		if n == "" || !utf8.ValidString(n) || utf8.RuneCountInString(n) > maxName {
			return nil, fmt.Errorf("each name is 1 to %d characters", maxName)
		}
		out[i] = n
	}
	return out, nil
}

func parse(address string) (point, error) {
	parts := strings.Split(strings.TrimSpace(address), "/")
	if len(parts) < 3 {
		return point{}, fmt.Errorf("%q: an OpenADR point is %s", address, forms)
	}
	head, rest := parts[0], parts[1:]
	switch head {
	case "event":
		if len(rest) == 3 && rest[2] != "next" {
			break
		}
		if len(rest) > 3 {
			break
		}
		n, err := names(rest[:2])
		if err != nil {
			return point{}, fmt.Errorf("%q: %w", address, err)
		}
		p := point{kind: kindValue, program: n[0], payload: n[1]}
		if len(rest) == 3 {
			p.kind = kindNext
		}
		return p, nil
	case "program":
		if len(rest) != 2 {
			break
		}
		n, err := names(rest[:1])
		if err != nil {
			return point{}, fmt.Errorf("%q: %w", address, err)
		}
		k, ok := map[string]kind{"active": kindActive, "event": kindEvent, "schedule": kindSchedule}[rest[1]]
		if !ok {
			return point{}, fmt.Errorf("%q: a program's point is active, event or schedule", address)
		}
		return point{kind: k, program: n[0]}, nil
	case "report":
		if len(rest) > 3 {
			break
		}
		n, err := names(rest)
		if err != nil {
			return point{}, fmt.Errorf("%q: %w", address, err)
		}
		p := point{kind: kindReport, program: n[0], payload: n[1]}
		if len(n) == 3 {
			p.resource = n[2]
		}
		return p, nil
	}
	return point{}, fmt.Errorf("%q: an OpenADR point is %s", address, forms)
}

func (p point) address() string {
	switch p.kind {
	case kindValue:
		return "event/" + escape(p.program) + "/" + escape(p.payload)
	case kindNext:
		return "event/" + escape(p.program) + "/" + escape(p.payload) + "/next"
	case kindActive:
		return "program/" + escape(p.program) + "/active"
	case kindEvent:
		return "program/" + escape(p.program) + "/event"
	case kindSchedule:
		return "program/" + escape(p.program) + "/schedule"
	}
	a := "report/" + escape(p.program) + "/" + escape(p.payload)
	if p.resource != "" {
		a += "/" + escape(p.resource)
	}
	return a
}
