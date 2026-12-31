// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package udsserver

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mod-bee/modbee-fabric/protocols/can"
	"github.com/mod-bee/modbee-fabric/protocols/canlink"
	"github.com/mod-bee/modbee-fabric/protocols/uds"
)

// Config is what core serves (/api/v1/uds-server/internal/config): the bus, the control unit's identifiers, and the map.
type Config struct {
	Version int          `json:"version"`
	Link    canlink.Link `json:"link"`
	Managed can.Managed  `json:"managed"`
	Frames  string       `json:"frames"`
	BRS     bool         `json:"bitRateSwitch"`
	// Unit is the identifier it is asked on, with the one it answers on when that is not the usual one: 7E3, 7E3/7EB.
	Unit string `json:"unit"`
	// SecurityKey (hexadecimal digits; "": none) is what a tester has to know before it writes or clears anything: its key
	// is the seed XOR this.
	SecurityKey string  `json:"securityKey"`
	ByteOrder   string  `json:"byteOrder"`
	Points      []Point `json:"points"`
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
	if err := c.Link.Check(c.Frames); err != nil {
		return nil, err
	}
	out := &compiled{cfg: c, records: map[uds.Record]*record{}, faults: map[[3]byte]*row{}}
	var err error
	if out.unit, err = uds.ParseID(c.Unit); err != nil {
		return nil, err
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
