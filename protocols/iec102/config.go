// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec102

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/client"
	"github.com/otfabric/go-iec60870-5/iec102/ree"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
)

// Config is an IEC 102 connection's config bag (edge-contract FIELD_PROTOCOLS 'iec-102').
type Config struct {
	// Line is the serial line: a port on the gateway or a serial server.
	iec60870.Line
	// LinkTiming is the link's answer time, retries, poll pause and frame gap.
	iec60870.LinkTiming

	// LinkAddress is the meter's link address; LinkAddressSize its field (0 none, 1, or 2 by default).
	LinkAddress     int  `json:"linkAddress"`
	LinkAddressSize *int `json:"linkAddressSize"`
	// CommonAddress is the measuring point address; CommonAddressSize its field (1, or 2 by default).
	CommonAddress     int `json:"commonAddress"`
	CommonAddressSize int `json:"commonAddressSize"`
	// Profile is standard (IEC 60870-5-102) or ree (the Spanish REE profile: a session with AccessKey around each
	// request, the tariff information, the clock set).
	Profile   string  `json:"profile"`
	AccessKey *uint32 `json:"accessKey"`
	// Totals is which integrated totals a point reads unless its options say: operational (default),
	// reset-operational, accounting or reset-accounting.
	Totals string `json:"totals"`
	// LookbackH is how far back a read asks for integration periods (hours; default 3).
	LookbackH int `json:"lookbackH"`
	// RefreshS: reads within this time of the meter's last answer use it (seconds; default 60; 0 every read asks).
	RefreshS *int `json:"refreshS"`
	// TimeZone is the zone of the meter's clock (an IANA name); empty is UTC.
	TimeZone string `json:"timeZone"`
	// ClockSync sets the meter's clock (REE): off, connect or periodic (every ClockSyncS seconds).
	ClockSync  string `json:"clockSync"`
	ClockSyncS int    `json:"clockSyncS"`
	TimeoutMs  int    `json:"timeoutMs"`
}

// The defaults of the settings a connection leaves out.
const (
	defaultLookback = 3 * time.Hour
	defaultRefresh  = time.Minute
	defaultTimeout  = 30 * time.Second
)

// families: each kind of integrated totals, with the read of a time range and the read of the oldest period of a
// range of addresses (Beckhoff TS650x 4.22.6 ff.).
var families = map[string]struct{ rangeRead, oldestRead iec102.TypeID }{
	"accounting":        {iec102.C_CI_NR_2, iec102.C_CI_NB_2},
	"reset-accounting":  {iec102.C_CI_NS_2, iec102.C_CI_NF_2},
	"operational":       {iec102.C_CI_NT_2, iec102.C_CI_NK_2},
	"reset-operational": {iec102.C_CI_NU_2, iec102.C_CI_NO_2},
}

func (c Config) ree() bool { return c.Profile == "ree" }

func (c Config) timeout() time.Duration {
	if c.TimeoutMs > 0 {
		return time.Duration(c.TimeoutMs) * time.Millisecond
	}
	return defaultTimeout
}

func (c Config) lookback() time.Duration {
	if c.LookbackH > 0 {
		return time.Duration(c.LookbackH) * time.Hour
	}
	return defaultLookback
}

func (c Config) refresh() time.Duration {
	if c.RefreshS != nil {
		return time.Duration(*c.RefreshS) * time.Second
	}
	return defaultRefresh
}

func (c Config) totals() string {
	if c.Totals == "" {
		return "operational"
	}
	return c.Totals
}

func (c Config) location() (*time.Location, error) {
	tz := strings.TrimSpace(c.TimeZone)
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("time zone %q: %w", tz, err)
	}
	return loc, nil
}

// client is the library's controlling station config for these settings (its OnState is the caller's).
func (c Config) client() (client.Config, error) {
	if err := c.Line.Check(); err != nil {
		return client.Config{}, err
	}
	if err := c.CheckTiming(); err != nil {
		return client.Config{}, err
	}
	loc, err := c.location()
	if err != nil {
		return client.Config{}, err
	}
	if _, ok := families[c.totals()]; !ok {
		return client.Config{}, fmt.Errorf("no integrated totals %q (operational, reset-operational, accounting or reset-accounting)", c.Totals)
	}
	switch c.Profile {
	case "", "standard":
	case "ree":
		if c.AccessKey == nil {
			return client.Config{}, errors.New("the REE profile needs the measuring point's access key")
		}
	default:
		return client.Config{}, fmt.Errorf("no profile %q (standard or ree)", c.Profile)
	}
	switch c.ClockSync {
	case "", "off":
	case "connect", "periodic":
		if !c.ree() {
			return client.Config{}, errors.New("setting the meter's clock is part of the REE profile")
		}
	default:
		return client.Config{}, fmt.Errorf("no clock setting %q (off, connect or periodic)", c.ClockSync)
	}
	size := iec102.DefaultLinkAddrSize
	if c.LinkAddressSize != nil {
		size = *c.LinkAddressSize
	}
	switch size {
	case 0:
		size = iec102.NoLinkAddr
	case 1, 2:
		if max := 1<<(8*size) - 2; c.LinkAddress < 0 || c.LinkAddress > max {
			return client.Config{}, fmt.Errorf("the meter's link address is 0 to %d with %d octets", max, size)
		}
	default:
		return client.Config{}, errors.New("a link address is 0, 1 or 2 octets")
	}
	caSize := c.CommonAddressSize
	if caSize == 0 {
		caSize = 2
	}
	if caSize != 1 && caSize != 2 {
		return client.Config{}, errors.New("a measuring point address is 1 or 2 octets")
	}
	if max := 1<<(8*caSize) - 1; c.CommonAddress < 0 || c.CommonAddress > max {
		return client.Config{}, fmt.Errorf("the measuring point address is 0 to %d with %d octets", max, caSize)
	}
	p := iec102.Params{CommonAddrSize: caSize, Location: loc}
	if c.ree() {
		p.Profile = ree.Profile
	}
	return client.Config{Link: c.Link(), LinkAddrSize: size, LinkAddr: uint16(c.LinkAddress), CommonAddr: uint16(c.CommonAddress),
		Params: p, PollInterval: c.Poll(), RequestTimeout: c.timeout()}, nil
}
