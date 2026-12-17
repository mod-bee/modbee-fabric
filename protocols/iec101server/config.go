// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec101server

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// Point is one row of the map as core serves it: a tag as one information object.
type Point = iec60870server.Point

// Config is what core serves (GET /internal/config): the station's line, its link and field sizes, its rules and its
// point map.
type Config struct {
	Version int                       `json:"version"`
	Line    iec60870server.SerialLine `json:"line"`
	// LinkTiming is the link's answer time, retries and frame gap (its poll pause is the controlling station's).
	Timing iec60870.LinkTiming `json:"timing"`
	// LinkMode is unbalanced (the controlling station polls; the default) or balanced (both send on their own).
	LinkMode string `json:"linkMode"`
	// LinkAddress is the gateway's link address; RemoteAddress the controlling station's (balanced transmission).
	LinkAddress   int `json:"linkAddress"`
	RemoteAddress int `json:"remoteAddress"`
	// The field sizes: the link address (0 none, balanced only; 1; 2), the cause of transmission (1, or 2 with the
	// originator address), the common address (1 or 2) and the information object address (1, 2 or 3).
	LinkAddressSize   int `json:"linkAddressSize"`
	CauseSize         int `json:"causeSize"`
	CommonAddressSize int `json:"commonAddressSize"`
	ObjectAddressSize int `json:"objectAddressSize"`
	// TimeTags: cp56 (CP56Time2a, types 30..37) or cp24 (CP24Time2a, types 2..16).
	TimeTags string `json:"timeTags"`
	// MeasuredClass2 sends the spontaneous reports of measured values as class 2 data (unbalanced transmission);
	// else every report is class 1.
	MeasuredClass2 bool `json:"measuredClass2"`
	// CyclicS reports the measured values every so many seconds (cause periodic, class 2); 0: never.
	CyclicS int `json:"cyclicS"`
	// QueueSize bounds each of the class 1 and class 2 queues.
	QueueSize     int    `json:"queueSize"`
	SelectTimeout int    `json:"selectTimeout"`
	ShortPulseMs  int    `json:"shortPulseMs"`
	LongPulseMs   int    `json:"longPulseMs"`
	TimeZone      string `json:"timeZone"`
	// Strict checks every ASDU sent and received against the IEC 101 profile.
	Strict bool    `json:"strict"`
	Points []Point `json:"points"`
}

func (c Config) balanced() bool { return c.LinkMode == "balanced" }

// line is the part of a config a connection is made with: a change of it opens the line again.
func (c Config) line() string {
	s := c
	s.Version, s.Points, s.CyclicS, s.SelectTimeout, s.ShortPulseMs, s.LongPulseMs = 0, nil, 0, 0, 0, 0
	b, _ := json.Marshal(s)
	return string(b)
}

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// asduParams are the ASDU's field sizes, its time tags in UTC or the gateway's local time.
func (c Config) asduParams() asdu.Params {
	p := asdu.Params{CauseSize: nonZero(c.CauseSize, 1), CommonAddrSize: nonZero(c.CommonAddressSize, 1), IOASize: nonZero(c.ObjectAddressSize, 2)}
	if c.TimeZone == "local" {
		p.Location = time.Local
	}
	return p
}

// params are the system parameters both stations agree on.
func (c Config) params() (iec101.Params, error) {
	p := iec101.DefaultParams()
	switch c.LinkMode {
	case "", "unbalanced":
	case "balanced":
		p.Mode = iec101.ModeBalanced
	default:
		return p, fmt.Errorf("no transmission %q (unbalanced or balanced)", c.LinkMode)
	}
	size := c.LinkAddressSize
	switch {
	case size == 0 && !c.balanced():
		return p, errors.New("unbalanced transmission needs a link address (1 or 2 octets)")
	case size < 0 || size > 2:
		return p, errors.New("a link address is 0, 1 or 2 octets")
	}
	if err := c.Timing.CheckTiming(); err != nil {
		return p, err
	}
	timing := c.Timing.Link()
	timing.FT12.AddrSize = size
	p.Link = timing
	max := 1<<(8*size) - 2 // all ones is the broadcast address
	if size > 0 && (c.LinkAddress < 0 || c.LinkAddress > max) {
		return p, fmt.Errorf("the gateway's link address is 0 to %d with %d octets", max, size)
	}
	if c.balanced() && size > 0 && (c.RemoteAddress < 0 || c.RemoteAddress > max) {
		return p, fmt.Errorf("the controlling station's link address is 0 to %d with %d octets", max, size)
	}
	p.ASDU = c.asduParams()
	if p.ASDU.CauseSize < 1 || p.ASDU.CauseSize > 2 || p.ASDU.CommonAddrSize < 1 || p.ASDU.CommonAddrSize > 2 || p.ASDU.IOASize < 1 || p.ASDU.IOASize > 3 {
		return p, errors.New("the cause is 1 or 2 octets, the common address 1 or 2, the object address 1, 2 or 3")
	}
	p.Strict = c.Strict
	return p.Normalize()
}

// rules are the station's rules of this config.
func (c Config) rules(p iec101.Params) iec60870server.Rules {
	return iec60870server.Rules{
		Layout:        iec60870server.Layout{Params: p.ASDU, MaxSize: p.ASDU.MaxSize, CP24: c.TimeTags == "cp24"},
		SelectTimeout: time.Duration(c.SelectTimeout) * time.Second,
		ShortPulse:    time.Duration(c.ShortPulseMs) * time.Millisecond,
		LongPulse:     time.Duration(c.LongPulseMs) * time.Millisecond,
		Delay:         true,
	}
}

// check is why a config cannot be served (the rules core checks, again), or nil.
func (c Config) check() error {
	if err := c.Line.Check(); err != nil {
		return err
	}
	p, err := c.params()
	if err != nil {
		return err
	}
	switch c.TimeTags {
	case "", "cp56", "cp24":
	default:
		return fmt.Errorf("no time tags %q (cp56 or cp24)", c.TimeTags)
	}
	if c.CyclicS < 0 || c.QueueSize < 0 {
		return errors.New("the cyclic period and the queue size are not negative")
	}
	return iec60870server.CheckPoints(c.Points, iec60870server.LimitsOf(p.ASDU))
}
