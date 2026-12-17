// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/apci"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// The monitor types a point is sent as (iec60870server's).
const (
	typeSingle     = iec60870server.TypeSingle
	typeDouble     = iec60870server.TypeDouble
	typeStep       = iec60870server.TypeStep
	typeBitstring  = iec60870server.TypeBitstring
	typeNormalized = iec60870server.TypeNormalized
	typeScaled     = iec60870server.TypeScaled
	typeFloat      = iec60870server.TypeFloat
	typeTotal      = iec60870server.TypeTotal
)

// Point is one row of the map as core serves it: a tag as one information object.
type Point = iec60870server.Point

// Link is the link's parameters (k, w; t1, t2, t3 in seconds).
type Link struct {
	K  int `json:"k"`
	W  int `json:"w"`
	T1 int `json:"t1"`
	T2 int `json:"t2"`
	T3 int `json:"t3"`
}

// Group is a redundancy group: the connections of one controlling station, one started at a time.
type Group struct {
	Name  string   `json:"name"`
	Allow []string `json:"allow"`
}

// Station is a controlling station of IEC 62351-5: its association id (AIM), its role, its certificate (pinned) or the
// authority's that signs it (PEM).
type Station struct {
	AIM         int    `json:"aim"`
	Role        string `json:"role"`
	Certificate string `json:"certificate"`
}

// Secure is the application-layer security of IEC 62351-5 with IEC TS 60870-5-7.
type Secure struct {
	Enabled       bool      `json:"enabled"`
	AssociationID int       `json:"associationId"`
	Stations      []Station `json:"stations"`
	StatisticsIOA int       `json:"statisticsIoa"`
}

// Config is what core serves (GET /internal/config): the station's settings and its point map.
type Config struct {
	Version          int      `json:"version"`
	Allow            []string `json:"allow"`
	RedundancyGroups []Group  `json:"redundancyGroups"`
	MaxSessions      int      `json:"maxSessions"`
	Link             Link     `json:"link"`
	EventQueue       int      `json:"eventQueue"`
	SelectTimeout    int      `json:"selectTimeout"`
	// ShortPulseMs and LongPulseMs are how long a single command's short and long pulse hold the commanded state.
	ShortPulseMs int     `json:"shortPulseMs"`
	LongPulseMs  int     `json:"longPulseMs"`
	TimeZone     string  `json:"timeZone"`
	TLS          bool    `json:"tls"`
	Secure       Secure  `json:"secure"`
	Points       []Point `json:"points"`
}

// station is the part of a config the listener is made with: a change of it starts the listener again.
func (c Config) station() string {
	s := c
	s.Version, s.Points = 0, nil
	b, _ := json.Marshal(s)
	return string(b)
}

// params are the link's parameters (the standard's where the config has none).
func (c Config) params() apci.Params {
	p := apci.DefaultParams()
	if c.Link.K > 0 {
		p.K = c.Link.K
	}
	if c.Link.W > 0 {
		p.W = c.Link.W
	}
	if c.Link.T1 > 0 {
		p.T1 = time.Duration(c.Link.T1) * time.Second
	}
	if c.Link.T2 > 0 {
		p.T2 = time.Duration(c.Link.T2) * time.Second
	}
	if c.Link.T3 >= 0 {
		p.T3 = time.Duration(c.Link.T3) * time.Second
	}
	return p
}

// asduParams are IEC 104's ASDU layout, its time tags in UTC or in the gateway's local time.
func (c Config) asduParams() asdu.Params {
	if c.TimeZone == "local" {
		return asdu.IEC104.In(time.Local)
	}
	return asdu.IEC104
}

// rules are the station's rules of this config.
func (c Config) rules() iec60870server.Rules {
	return iec60870server.Rules{
		Layout:             iec60870server.Layout{Params: c.asduParams(), MaxSize: 249},
		SelectTimeout:      time.Duration(c.SelectTimeout) * time.Second,
		ShortPulse:         time.Duration(c.ShortPulseMs) * time.Millisecond,
		LongPulse:          time.Duration(c.LongPulseMs) * time.Millisecond,
		TimeTaggedCommands: true,
	}
}

// allowed tells whether an address is in a list of addresses and networks (an empty list allows any).
func allowed(list []string, addr netip.Addr) bool {
	if len(list) == 0 {
		return true
	}
	addr = addr.Unmap()
	for _, e := range list {
		e = strings.TrimSpace(e)
		if p, err := netip.ParsePrefix(e); err == nil && p.Contains(addr) {
			return true
		}
		if a, err := netip.ParseAddr(e); err == nil && a.Unmap() == addr {
			return true
		}
	}
	return false
}

// check is why a config cannot be served (the rules core checks, again), or nil.
func (c Config) check() error {
	if err := c.params().Validate(); err != nil {
		return err
	}
	for _, list := range append([][]string{c.Allow}, groupLists(c.RedundancyGroups)...) {
		for _, e := range list {
			if _, err := netip.ParsePrefix(e); err == nil {
				continue
			}
			if _, err := netip.ParseAddr(e); err != nil {
				return fmt.Errorf("%q is not an address or a network", e)
			}
		}
	}
	return iec60870server.CheckPoints(c.Points, iec60870server.LimitsOf(asdu.IEC104))
}

func groupLists(gs []Group) [][]string {
	out := make([][]string, len(gs))
	for i, g := range gs {
		out[i] = g.Allow
	}
	return out
}
