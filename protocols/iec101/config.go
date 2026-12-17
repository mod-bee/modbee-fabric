// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec101

import (
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
)

// Config is an IEC 101 connection's config bag (edge-contract FIELD_PROTOCOLS 'iec-101').
type Config struct {
	// Line is the serial line: a port on the gateway or a serial server.
	iec60870.Line
	// LinkTiming is the link's answer time, retries, poll pause and frame gap.
	iec60870.LinkTiming

	// LinkMode is unbalanced (the gateway polls; the default) or balanced.
	LinkMode string `json:"linkMode"`
	// LinkAddress is the station's link address; in balanced transmission the address the gateway's frames carry.
	LinkAddress int `json:"linkAddress"`
	// OwnAddress is the gateway's link address in balanced transmission.
	OwnAddress int `json:"ownAddress"`
	// The field sizes, as the station is set: the link address (0 none, balanced only; 1 by default; 2), the common
	// address (1 by default, or 2), the cause of transmission (1, or 2 with the originator address) and the
	// information object address (1, 2 by default, or 3).
	LinkAddressSize   *int `json:"linkAddressSize"`
	CommonAddressSize int  `json:"commonAddressSize"`
	CauseSize         int  `json:"causeSize"`
	ObjectAddressSize int  `json:"objectAddressSize"`
	// Originator is the originator address the gateway's requests carry with a two-octet cause (0 to 255).
	Originator int `json:"originator"`
	// TestIntervalS tests an idle balanced line this often (seconds; 0: never; absent: 10).
	TestIntervalS *int `json:"testIntervalS"`
	// SenderAddress: a balanced line's link answers carry the gateway's own address instead of the station's.
	SenderAddress bool `json:"senderAddress"`
	// Strict checks every ASDU sent and received against the IEC 101 profile.
	Strict bool `json:"strict"`

	// App is what the connection runs on its own and how its writes command.
	iec60870.App
}

// defaultTestInterval: how often an idle balanced line is tested when the connection does not say.
const defaultTestInterval = 10 * time.Second

func (c Config) balanced() bool { return c.LinkMode == "balanced" }

// params are the system parameters both stations agree on, from the settings.
func (c Config) params() (iec101.Params, error) {
	if err := c.Line.Check(); err != nil {
		return iec101.Params{}, err
	}
	if err := c.CheckTiming(); err != nil {
		return iec101.Params{}, err
	}
	if err := c.App.Check(); err != nil {
		return iec101.Params{}, err
	}
	p := iec101.DefaultParams()
	switch c.LinkMode {
	case "", "unbalanced":
	case "balanced":
		p.Mode = iec101.ModeBalanced
	default:
		return p, fmt.Errorf("no transmission %q (unbalanced or balanced)", c.LinkMode)
	}
	size := 1
	if c.LinkAddressSize != nil {
		size = *c.LinkAddressSize
	}
	switch {
	case size == 0 && !c.balanced():
		return p, errors.New("unbalanced transmission needs a link address (1 or 2 octets)")
	case size < 0 || size > 2:
		return p, errors.New("a link address is 0, 1 or 2 octets")
	}
	timing := c.Link()
	timing.FT12.AddrSize = size
	timing.SenderAddr = c.SenderAddress
	p.Link = timing
	max := 1<<(8*size) - 2 // all ones is the broadcast address
	if size > 0 && (c.LinkAddress < 0 || c.LinkAddress > max) {
		return p, fmt.Errorf("the station's link address is 0 to %d with %d octets", max, size)
	}
	if c.balanced() && size > 0 && (c.OwnAddress < 0 || c.OwnAddress > max) {
		return p, fmt.Errorf("the gateway's link address is 0 to %d with %d octets", max, size)
	}
	p.ASDU = asdu.Params{CauseSize: nonZero(c.CauseSize, 1), CommonAddrSize: nonZero(c.CommonAddressSize, 1), IOASize: nonZero(c.ObjectAddressSize, 2)}
	if c.Originator < 0 || c.Originator > 255 {
		return p, errors.New("the originator address is 0 to 255")
	}
	loc, _ := c.Location()
	p.ASDU.Location = loc
	p.Strict = c.Strict
	return p.Normalize()
}

func nonZero(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// client is the library's controlling station config for these parameters (its Handler and OnState are the
// caller's).
func (c Config) client(p iec101.Params) client.Config {
	cfg := client.Config{Params: p, LinkAddr: uint16(c.LinkAddress), OwnAddr: uint16(c.OwnAddress), PollInterval: c.Poll(),
		RequestTimeout: c.Timeout(), TestInterval: defaultTestInterval, Originator: uint8(c.Originator)}
	if c.TestIntervalS != nil {
		cfg.TestInterval = time.Duration(*c.TestIntervalS) * time.Second
		if *c.TestIntervalS == 0 {
			cfg.TestInterval = -1 // never
		}
	}
	return cfg
}
