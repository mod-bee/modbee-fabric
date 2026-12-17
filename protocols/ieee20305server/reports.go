// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305server

import (
	"math"
	"strings"

	"github.com/mod-bee/modbee-fabric/protocols/ieee20305"
	sep "github.com/otfabric/go-ieee20305"
)

// derResources: the DER resources a device puts, by WADL resource, and their part of a report's address.
var derResources = map[string]string{"DERStatus": "status", "DERSettings": "settings", "DERCapability": "capability", "DERAvailability": "availability"}

// posted writes what a device posted (a request the server answered with success) to the tags the reports map.
func (s *Server) posted(cfg Config, p posted) {
	if part, ok := derResources[p.resource]; ok {
		prefix := "der/" + part + "/"
		for _, r := range cfg.Reports {
			if !strings.HasPrefix(r.Address, prefix) || !from(r, p.lfdi) {
				continue
			}
			if v, ok := ieee20305.Element(p.doc, strings.TrimPrefix(r.Address, prefix)); ok {
				s.queue(cfg, r, p.lfdi, v)
			}
		}
		return
	}
	var readings []sep.MirrorMeterReading
	switch d := p.doc.(type) {
	case *sep.MirrorUsagePoint:
		readings = d.MirrorMeterReading
	case *sep.MirrorMeterReading:
		readings = []sep.MirrorMeterReading{*d}
	case *sep.MirrorMeterReadingList:
		readings = d.MirrorMeterReading
	default:
		return
	}
	for _, mmr := range readings {
		v, ok := s.readingValue(mmr)
		if !ok || mmr.Description == nil {
			continue
		}
		s.mu.Lock()
		s.count.readings++
		s.mu.Unlock()
		s.report(cfg, p.lfdi, "mirror/"+string(*mmr.Description), v)
	}
}

// readingValue is a mirrored reading's value: its last reading's value times ten to its reading type's multiplier
// (the one its mRID was posted with first, when this post has none).
func (s *Server) readingValue(mmr sep.MirrorMeterReading) (float64, bool) {
	key := string(mmr.MRID)
	s.mu.Lock()
	if s.multipliers == nil {
		s.multipliers = map[string]int{}
	}
	if mmr.ReadingType != nil && mmr.ReadingType.PowerOfTenMultiplier != nil {
		s.multipliers[key] = int(*mmr.ReadingType.PowerOfTenMultiplier)
	}
	mult := s.multipliers[key]
	s.mu.Unlock()
	var value *sep.Int48
	if mmr.Reading != nil {
		value = mmr.Reading.Value
	}
	for _, set := range mmr.MirrorReadingSet {
		if n := len(set.Reading); n > 0 && set.Reading[n-1].Value != nil {
			value = set.Reading[n-1].Value
		}
	}
	if value == nil {
		return 0, false
	}
	return float64(*value) * math.Pow10(mult), true
}

// from: the report takes what this device posts.
func from(r Report, lfdi string) bool { return r.Device == "" || strings.EqualFold(r.Device, lfdi) }

// report writes a value at an address from a device to the tags mapped to it.
func (s *Server) report(cfg Config, lfdi, address string, v any) {
	for _, r := range cfg.Reports {
		if r.Address == address && from(r, lfdi) {
			s.queue(cfg, r, lfdi, v)
		}
	}
}

func (s *Server) queue(cfg Config, r Report, lfdi string, v any) {
	who := lfdi
	if d, ok := cfg.device(lfdi); ok && d.Name != "" {
		who = d.Name
	}
	select {
	case s.writes <- write{tagID: r.TagID, v: v, client: who}:
	default:
		s.stats.Fail("writes from devices are arriving faster than core takes them: one was dropped")
	}
}
