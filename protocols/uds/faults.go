// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package uds

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Fault is one a control unit stores: its number of three bytes, and what its status says.
type Fault struct {
	Code   [3]byte
	Status byte
}

// The bits of a fault's status (ISO 14229-1) that points ask for.
const (
	StatusActive    = 0x01 // the last test failed
	StatusPending   = 0x04 // failed in this or the last round, not yet confirmed
	StatusConfirmed = 0x08 // stored
)

var statusOf = map[string]byte{"active": StatusActive, "pending": StatusPending, "confirmed": StatusConfirmed}

// code writes a fault as workshops do: P0301, with its kind of failure behind it when there is a third byte (P0301-11).
func code(b []byte) string {
	s := fmt.Sprintf("%c%X%X%02X", "PCBU"[b[0]>>6], b[0]>>4&3, b[0]&0xF, b[1])
	if len(b) > 2 && b[2] != 0 {
		s += fmt.Sprintf("-%02X", b[2])
	}
	return s
}

func (f Fault) String() string { return code(f.Code[:]) }

var (
	codeForm = regexp.MustCompile(`(?i)^([PCBU])([0-3])([0-9A-F]{3})(?:-([0-9A-F]{2}))?$`)
	hexForm  = regexp.MustCompile(`(?i)^(?:0x)?([0-9A-F]{6})$`)
)

// parseCode reads P0301, P0301-11 or a maker's own six digits; exact says that the kind of failure counts too.
func parseCode(s string) (b [3]byte, exact bool, err error) {
	s = strings.TrimSpace(s)
	if m := codeForm.FindStringSubmatch(s); m != nil {
		rest, _ := strconv.ParseUint(m[3], 16, 16)
		b[0] = byte(strings.IndexByte("PCBU", strings.ToUpper(m[1])[0]))<<6 | (m[2][0]-'0')<<4 | byte(rest>>8)
		b[1] = byte(rest)
		if m[4] != "" {
			kind, _ := strconv.ParseUint(m[4], 16, 8)
			b[2], exact = byte(kind), true
		}
		return b, exact, nil
	}
	if m := hexForm.FindStringSubmatch(s); m != nil {
		n, _ := strconv.ParseUint(m[1], 16, 32)
		return [3]byte{byte(n >> 16), byte(n >> 8), byte(n)}, true, nil
	}
	return b, false, fmt.Errorf("a fault is named by its code (P0301, or P0301-11 with its kind of failure), or by six digits, not %q", s)
}

// matches says whether a stored fault is the one a point names.
func (f Fault) matches(want [3]byte, exact bool) bool {
	return f.Code[0] == want[0] && f.Code[1] == want[1] && (!exact || f.Code[2] == want[2])
}

// ReadFaults takes the faults out of an answer to 19 02: after its kind come the bits its status has, then each fault.
func ReadFaults(answer []byte) ([]Fault, error) {
	if len(answer) < 2 || (len(answer)-2)%4 != 0 {
		return nil, errors.New("the list of faults is not whole")
	}
	out := make([]Fault, 0, len(answer)/4)
	for b := answer[2:]; len(b) > 0; b = b[4:] {
		out = append(out, Fault{Code: [3]byte(b[:3]), Status: b[3]})
	}
	return out, nil
}

// readStored takes the faults out of an answer of the emissions diagnostics: how many, then two bytes each.
func readStored(answer []byte) ([]Fault, error) {
	if len(answer) == 0 {
		return nil, errors.New("the list of faults is not whole")
	}
	n, b := int(answer[0]), answer[1:]
	if len(b) < 2*n {
		return nil, errors.New("the list of faults is not whole")
	}
	var out []Fault
	for i := range n {
		if b[2*i] != 0 || b[2*i+1] != 0 {
			out = append(out, Fault{Code: [3]byte{b[2*i], b[2*i+1]}})
		}
	}
	return out, nil
}

// tidy takes the noise of a scale like 100/255 off a value.
func tidy(f float64) float64 { return math.Round(f*1e6) / 1e6 }
