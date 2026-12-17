// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102server

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/otfabric/go-iec60870-5/iec102"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// What a row of the map is.
const (
	// KindTotal is an integrated total (a counter reading) of a record's integration periods.
	KindTotal = "total"
	// KindSingle is single-point information (M_SP_TA_2) of a record: each change with its time.
	KindSingle = "single"
)

// The families of integrated totals.
const (
	FamilyAccounting       = "accounting"
	FamilyResetAccounting  = "reset-accounting"
	FamilyOperational      = "operational"
	FamilyResetOperational = "reset-operational"
	defaultKeepDays        = 40
	maxSinglePointsKept    = 1000
)

// Record is a record address of integration periods: its family of totals, the octets of a counter, how long a
// period is, and how many periods are kept.
type Record struct {
	Record    int    `json:"record"`
	Family    string `json:"family"`
	Octets    int    `json:"octets"`
	PeriodMin int    `json:"periodMin"`
	// Keep is the periods kept; 0: forty days' worth.
	Keep int `json:"keep"`
}

// keep is how many periods the record keeps.
func (r Record) keep() int {
	if r.Keep > 0 {
		return r.Keep
	}
	return defaultKeepDays * 24 * 60 / r.PeriodMin
}

// reset tells whether the family's totals are the increment over the period (periodical reset).
func (r Record) reset() bool {
	return r.Family == FamilyResetAccounting || r.Family == FamilyResetOperational
}

// typeID is the record's ASDU type: its family and counter width.
func (r Record) typeID() iec102.TypeID {
	base := map[string]iec102.TypeID{FamilyAccounting: iec102.M_IT_TA_2, FamilyResetAccounting: iec102.M_IT_TD_2,
		FamilyOperational: iec102.M_IT_TG_2, FamilyResetOperational: iec102.M_IT_TK_2}[r.Family]
	switch r.Octets {
	case 3:
		return base + 1
	case 2:
		return base + 2
	}
	return base
}

// Point is one row of the map as core serves it.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	Kind     string `json:"kind"`
	// Record is the record address; Address the total's address (1..255) or the single point's (0..255).
	Record  int `json:"record"`
	Address int `json:"address"`
}

// Config is what core serves (GET /internal/config): the station's line, its identity and session, its records and
// its map.
type Config struct {
	Version int                       `json:"version"`
	Line    iec60870server.SerialLine `json:"line"`
	Timing  iec60870.LinkTiming       `json:"timing"`
	// LinkAddressSize is the link address field: 0 none, 1 or 2 octets; CommonAddressSize 1 or 2.
	LinkAddressSize   int `json:"linkAddressSize"`
	LinkAddress       int `json:"linkAddress"`
	CommonAddressSize int `json:"commonAddressSize"`
	CommonAddress     int `json:"commonAddress"`
	// Standard, Manufacturer and Product answer the read of the product specification.
	Standard     int   `json:"standard"`
	Manufacturer int   `json:"manufacturer"`
	Product      int64 `json:"product"`
	// Profile is standard or ree (the REE session: an access key opens it).
	Profile   string   `json:"profile"`
	AccessKey int64    `json:"accessKey"`
	TimeZone  string   `json:"timeZone"`
	Records   []Record `json:"records"`
	Points    []Point  `json:"points"`
}

// line is the part of a config a connection is made with: a change of it opens the line again.
func (c Config) line() string {
	s := c
	s.Version, s.Points, s.Records = 0, nil, nil
	b, _ := json.Marshal(s)
	return string(b)
}

func (c Config) record(n int) (Record, bool) {
	for _, r := range c.Records {
		if r.Record == n {
			return r, true
		}
	}
	return Record{}, false
}

// check is why a config cannot be served (the rules core checks, again), or nil.
func (c Config) check() error {
	if err := c.Line.Check(); err != nil {
		return err
	}
	if err := c.Timing.CheckTiming(); err != nil {
		return err
	}
	if c.LinkAddressSize < 0 || c.LinkAddressSize > 2 || c.CommonAddressSize < 0 || c.CommonAddressSize > 2 {
		return errors.New("the link address is 0, 1 or 2 octets, the common address 1 or 2")
	}
	if c.LinkAddressSize > 0 && (c.LinkAddress < 0 || c.LinkAddress > 1<<(8*c.LinkAddressSize)-2) {
		return fmt.Errorf("the link address does not fit %d octets", c.LinkAddressSize)
	}
	ca := c.CommonAddressSize
	if ca == 0 {
		ca = 2
	}
	if c.CommonAddress < 0 || c.CommonAddress > 1<<(8*ca)-1 {
		return fmt.Errorf("the common address does not fit %d octets", ca)
	}
	if c.Standard < 0 || c.Standard > 255 || c.Manufacturer < 0 || c.Manufacturer > 255 || c.Product < 0 || c.Product > 1<<32-1 {
		return errors.New("the standard and manufacturer are 0-255, the product code 0-4294967295")
	}
	if c.Profile != "" && c.Profile != "standard" && c.Profile != "ree" {
		return fmt.Errorf("no profile %q (standard or ree)", c.Profile)
	}
	if c.AccessKey < 0 || c.AccessKey > 1<<32-1 {
		return errors.New("the access key is 0-4294967295")
	}
	seenRecord := map[int]bool{}
	for _, r := range c.Records {
		if r.Record < 1 || r.Record > 255 || seenRecord[r.Record] {
			return fmt.Errorf("record address %d: 1-255, once", r.Record)
		}
		seenRecord[r.Record] = true
		if r.typeID() == 0 || (r.Octets != 2 && r.Octets != 3 && r.Octets != 4) {
			return fmt.Errorf("record %d: a family of totals and a counter of 2, 3 or 4 octets", r.Record)
		}
		if r.PeriodMin < 1 || 1440%r.PeriodMin != 0 {
			return fmt.Errorf("record %d: an integration period divides a day (1, 5, 15, 60 minutes...)", r.Record)
		}
		if r.Keep < 0 {
			return fmt.Errorf("record %d: the periods kept are not negative", r.Record)
		}
	}
	seen := map[string]string{}
	for _, p := range c.Points {
		at := fmt.Sprintf("%d/%d", p.Record, p.Address)
		switch p.Kind {
		case KindTotal:
			if _, ok := c.record(p.Record); !ok {
				return fmt.Errorf("%s: record %d is not listed", p.Path, p.Record)
			}
			if p.DataType != "int" && p.DataType != "float" {
				return fmt.Errorf("%s: a total is an int or float tag", p.Path)
			}
			if p.Address < 1 || p.Address > 255 {
				return fmt.Errorf("%s: a total's address is 1-255", p.Path)
			}
		case KindSingle:
			if _, ok := c.record(p.Record); ok || p.Record < 1 || p.Record > 255 {
				return fmt.Errorf("%s: single points go in a record address of their own (50-55), not one of totals", p.Path)
			}
			if p.DataType != "bool" && p.DataType != "int" {
				return fmt.Errorf("%s: a single point is a bool or int tag", p.Path)
			}
			if p.Address < 0 || p.Address > 255 {
				return fmt.Errorf("%s: a single point's address is 0-255", p.Path)
			}
		default:
			return fmt.Errorf("%s: no kind %q (total or single)", p.Path, p.Kind)
		}
		if o, ok := seen[at]; ok {
			return fmt.Errorf("%s clashes with %s at %s", p.Path, o, at)
		}
		seen[at] = p.Path
	}
	return nil
}
