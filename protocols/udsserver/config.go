// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package udsserver

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/doip"
	"github.com/mod-bee/modbee-fabric/protocols/uds"
)

// Config is what core serves (/api/v1/uds-server/internal/config): the bus, the control unit's identifiers, and the map.
type Config struct {
	Version int `json:"version"`
	// Link's transport "ethernet" is DoIP (ISO 13400-2), as Ethernet says it; the others are the CAN bus's.
	Link     canlink.Link `json:"link"`
	Ethernet Ethernet     `json:"ethernet"`
	Managed  can.Managed  `json:"managed"`
	Frames   string       `json:"frames"`
	BRS      bool         `json:"bitRateSwitch"`
	// Unit is the identifier it is asked on, with the one it answers on when that is not the usual one: 7E3, 7E3/7EB. Over
	// Ethernet it is the logical address: 1001.
	Unit string `json:"unit"`
	// SecurityKey (hexadecimal digits; "": none) is what a tester has to know before it writes or clears anything: its key
	// is the seed XOR this.
	SecurityKey string  `json:"securityKey"`
	ByteOrder   string  `json:"byteOrder"`
	Points      []Point `json:"points"`
}

// Ethernet is how testers reach the control unit over the network.
type Ethernet struct {
	// Port: 0 is the standard's, 13400, or 3496 when it is encrypted.
	Port int `json:"port"`
	// VIN is the vehicle's number it says it has ("": none).
	VIN string `json:"vin"`
	// Testers is how many may be connected at once.
	Testers int `json:"testers"`
	// Allow is the addresses and networks testers may ask from (empty: any).
	Allow []string `json:"allow"`
	// Encrypted: testers connect with TLS, and know the gateway by its certificate.
	Encrypted bool `json:"encrypted"`
}

func (e Ethernet) check() error {
	switch {
	case e.Port < 0 || e.Port > 65535:
		return fmt.Errorf("the port is 1 to 65535, not %d", e.Port)
	case e.VIN != "" && len(e.VIN) != 17:
		return fmt.Errorf("a vehicle's number has 17 characters, not %d", len(e.VIN))
	case e.Testers < 1 || e.Testers > 255:
		return fmt.Errorf("1 to 255 testers may be connected at once, not %d", e.Testers)
	}
	for _, a := range e.Allow {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return fmt.Errorf("%q is not an address or a network", a)
			}
		}
	}
	return nil
}

// ethernet says whether testers reach it over the network.
func (c Config) ethernet() bool { return c.Link.Transport == "ethernet" }

// where is what it is on, for a person.
func (c Config) where() string {
	if c.ethernet() {
		return fmt.Sprintf("TCP port %d", c.Ethernet.Port)
	}
	return c.Link.Where()
}

// Point is a row of the map: a tag the control unit has.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	// Address is the UDS driver's: did:0200, did:0200:3 (with its wire type, a bool's bit and its byte order), pid:05; or
	// fault:P0217, a fault that is active while the tag is true.
	Address   string `json:"address"`
	WireType  string `json:"wireType"`
	Bit       int    `json:"bit"`
	ByteOrder string `json:"byteOrder"`
	// Writable: a tester may write it (a data identifier's).
	Writable bool `json:"writable"`
}

type row struct {
	pt    Point
	place *uds.Place // nil: a fault
}

// record is what is read at once: its rows, in the order they lie.
type record struct {
	uds.Record
	rows   []*row
	length int
}

type compiled struct {
	cfg     Config
	unit    uds.ID
	secret  []byte
	records map[uds.Record]*record
	faults  map[[3]byte]*row
	order   [][3]byte // the faults, as the map has them
}

func (c Config) compile() (*compiled, error) {
	c.Frames = cmp.Or(c.Frames, "classic")
	if c.Frames != "classic" && c.Frames != "fd" {
		return nil, fmt.Errorf("frames is classic or fd, not %q", c.Frames)
	}
	check := func() error { return c.Link.Check(c.Frames) }
	if c.ethernet() {
		if c.Ethernet.Port == 0 {
			c.Ethernet.Port = doip.Port
			if c.Ethernet.Encrypted {
				c.Ethernet.Port = doip.TLSPort
			}
		}
		check = c.Ethernet.check
	}
	if err := check(); err != nil {
		return nil, err
	}
	out := &compiled{cfg: c, records: map[uds.Record]*record{}, faults: map[[3]byte]*row{}}
	var err error
	if out.unit, err = uds.ParseID(c.Unit); err != nil {
		return nil, err
	}
	if out.unit.Logical != c.ethernet() {
		if c.ethernet() {
			return nil, fmt.Errorf("%s is not a logical address: over Ethernet a control unit has one of four hexadecimal digits (1001)", c.Unit)
		}
		return nil, fmt.Errorf("%s is not an identifier on a CAN bus (7E3)", c.Unit)
	}
	if out.unit.Logical && (doip.IsTester(uint16(out.unit.To)) || out.unit.To >= 0xE000) {
		return nil, fmt.Errorf("%s is not a control unit's logical address: 0E00 to 0FFF are testers', and E000 and up are for asking several at once", out.unit)
	}
	if key := strings.TrimPrefix(strings.ToLower(strings.ReplaceAll(c.SecurityKey, " ", "")), "0x"); key != "" {
		if out.secret, err = hex.DecodeString(key); err != nil {
			return nil, errors.New("the security key is pairs of hexadecimal digits (1A2B3C4D)")
		}
	}
	for _, p := range c.Points {
		if err := out.add(p); err != nil {
			return nil, fmt.Errorf("%s: %w", p.Path, err)
		}
	}
	for _, r := range out.records {
		if err := r.check(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *compiled) add(p Point) error {
	r := &row{pt: p}
	address := strings.TrimSpace(p.Address)
	if kind, name, ok := strings.Cut(address, ":"); ok && strings.EqualFold(kind, "fault") {
		id, err := uds.ParseFault(name)
		if err != nil {
			return err
		}
		if had := c.faults[id]; had != nil {
			return fmt.Errorf("fault %s is %s's already", name, had.pt.Path)
		}
		c.faults[id] = r
		c.order = append(c.order, id)
		return nil
	}
	var err error
	if r.place, err = uds.Serve(address, p.WireType, p.Bit, cmp.Or(p.ByteOrder, c.cfg.ByteOrder) != "little"); err != nil {
		return err
	}
	k := r.place.Record()
	if p.Writable && k.Service != uds.SvcRead {
		return errors.New("live data is read, not written: a tester writes data identifiers")
	}
	rec := c.records[k]
	if rec == nil {
		rec = &record{Record: k}
		c.records[k] = rec
	}
	rec.rows = append(rec.rows, r)
	return nil
}

// check puts the rows in their order: a text is as long as it is, so it is the last.
func (r *record) check() error {
	slices.SortStableFunc(r.rows, func(a, b *row) int { return a.place.Start() - b.place.Start() })
	for i, x := range r.rows {
		if x.place.Text() && i < len(r.rows)-1 {
			return fmt.Errorf("%s: %s is text, as long as it is, and %s lies behind it: put the text last", r.Record, x.pt.Path, r.rows[i+1].pt.Path)
		}
		r.length = max(r.length, x.place.End())
	}
	return nil
}
