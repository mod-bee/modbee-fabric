// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// What an address names.
type kind int

const (
	kindTotal   kind = iota // an integrated total of a record
	kindSingle              // a single point of a record (a list address)
	kindTime                // the meter's clock
	kindProduct             // the manufacturer and product specification
	kindTariff              // the REE tariff information of a contract register
)

// The forms (edge-contract IEC102_ADDRESS): a record address and an integrated total address 1-255, a single point's
// address 0-255, a tariff register 1-255.
const (
	nonZeroOctet = `(25[0-5]|2[0-4]\d|1\d\d|[1-9]\d?)`
	octet        = `(25[0-5]|2[0-4]\d|1?\d?\d)`
)

var (
	totalForm  = regexp.MustCompile(`^` + nonZeroOctet + `/` + nonZeroOctet + `$`)
	singleForm = regexp.MustCompile(`^` + nonZeroOctet + `/sp/` + octet + `$`)
	tariffForm = regexp.MustCompile(`^tariff/` + nonZeroOctet + `(/stored)?$`)
)

type addr struct {
	kind   kind
	record uint8
	object uint8
	stored bool // kindTariff: the stored values, not the current ones
}

const usage = "<record address>/<integrated total address> (11/1), <record address>/sp/<address> (52/sp/3), time, product, " +
	"or tariff/<register> (tariff/134, tariff/134/stored)"

func octetOf(s string) uint8 { n, _ := strconv.Atoi(s); return uint8(n) }

func parse(address string) (addr, error) {
	s := strings.TrimSpace(address)
	switch s {
	case "time":
		return addr{kind: kindTime}, nil
	case "product":
		return addr{kind: kindProduct}, nil
	}
	if m := totalForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindTotal, record: octetOf(m[1]), object: octetOf(m[2])}, nil
	}
	if m := singleForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindSingle, record: octetOf(m[1]), object: octetOf(m[2])}, nil
	}
	if m := tariffForm.FindStringSubmatch(s); m != nil {
		return addr{kind: kindTariff, record: octetOf(m[1]), stored: m[2] != ""}, nil
	}
	return addr{}, fmt.Errorf("%q is not an IEC 102 address: %s", address, usage)
}

func (a addr) key() string {
	switch a.kind {
	case kindTotal:
		return fmt.Sprintf("%d/%d", a.record, a.object)
	case kindSingle:
		return fmt.Sprintf("%d/sp/%d", a.record, a.object)
	case kindTime:
		return "time"
	case kindProduct:
		return "product"
	}
	if a.stored {
		return fmt.Sprintf("tariff/%d/stored", a.record)
	}
	return fmt.Sprintf("tariff/%d", a.record)
}
