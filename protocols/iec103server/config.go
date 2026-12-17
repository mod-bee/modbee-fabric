// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103server

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// What a row of the map is.
const (
	// KindIndication is a binary signal: a time-tagged message (ASDU 1) with its function type and information number,
	// reported on change and to a general interrogation; a writable one is switched by a general command (ASDU 20).
	KindIndication = "indication"
	// KindMeasurand is one value of a set of measurands (ASDU 3, or 9 for information number 148), sent cyclically as
	// class 2 data.
	KindMeasurand = "measurand"
	// KindGeneric is a generic data entry (group, entry) of the generic services: read, interrogated, written.
	KindGeneric = "generic"
	// KindChannel is an analogue channel of the disturbance records (its actual channel number).
	KindChannel = "channel"
)

// Point is one row of the map as core serves it.
type Point struct {
	TagID    string `json:"tagId"`
	Path     string `json:"path"`
	DataType string `json:"dataType"`
	Kind     string `json:"kind"`
	// Fun and Inf are the function type and information number (indication, measurand).
	Fun int `json:"fun"`
	Inf int `json:"inf"`
	// Position is a measurand's place in its set (1 first).
	Position int `json:"position"`
	// Scale is the tag value a measurand's full scale stands for (1.2 or 2.4 times its rated value), a channel's too;
	// 0: 1.
	Scale float64 `json:"scale"`
	// Group and Entry are a generic entry's generic identification number.
	Group int `json:"group"`
	Entry int `json:"entry"`
	// Channel is a channel's actual channel number (ACC, 1..255).
	Channel int `json:"channel"`
	// Writable: an indication a general command switches, a generic entry a generic write changes.
	Writable bool `json:"writable"`
}

func (p Point) scale() float64 {
	if p.Scale == 0 {
		return 1
	}
	return p.Scale
}

// Disturbances is the gateway's disturbance recorder: when the trigger tag turns on, the channels and the indications
// are recorded every interval, before and after, and kept for the transfer of disturbance data.
type Disturbances struct {
	Enabled bool   `json:"enabled"`
	Trigger string `json:"trigger"`
	// IntervalMs is the time between two values (1..65 ms).
	IntervalMs int `json:"intervalMs"`
	// Before and After are the values recorded before the trigger and from it on.
	Before int `json:"before"`
	After  int `json:"after"`
}

// Config is what core serves (GET /internal/config): the station's line, its identification and its map.
type Config struct {
	Version int                       `json:"version"`
	Line    iec60870server.SerialLine `json:"line"`
	Timing  iec60870.LinkTiming       `json:"timing"`
	// LinkAddress is the equipment's link address (0..254); CommonAddress its common address (0: the link address).
	LinkAddress   int `json:"linkAddress"`
	CommonAddress int `json:"commonAddress"`
	// FunctionType is the equipment's main function type (the identification's, the disturbances').
	FunctionType int `json:"functionType"`
	// Compatibility is the identification's compatibility level (COL): 2 without, 3 with the generic services.
	Compatibility int `json:"compatibility"`
	// Manufacturer (8 characters) and Software (4 characters) are the identification's texts.
	Manufacturer string `json:"manufacturer"`
	Software     string `json:"software"`
	// MeasurandMs is how often the measurands are offered as class 2 data.
	MeasurandMs int `json:"measurandMs"`
	// SyncTimeoutH: time tags are flagged invalid this many hours after the last clock synchronisation (0: 23).
	SyncTimeoutH int `json:"syncTimeoutH"`
	// AnswerBroadcastSync answers a broadcast clock synchronisation too.
	AnswerBroadcastSync bool         `json:"answerBroadcastSync"`
	TimeZone            string       `json:"timeZone"`
	Disturbances        Disturbances `json:"disturbances"`
	Points              []Point      `json:"points"`
}

// line is the part of a config a connection is made with: a change of it opens the line again.
func (c Config) line() string {
	s := c
	s.Version, s.Points, s.MeasurandMs, s.Disturbances = 0, nil, 0, Disturbances{}
	b, _ := json.Marshal(s)
	return string(b)
}

// carries are the tag types each kind of row carries.
var carries = map[string][]string{
	KindIndication: {"bool", "int"}, KindMeasurand: {"int", "float"}, KindGeneric: {"bool", "int", "float", "string"}, KindChannel: {"int", "float"},
}

// setSize is how many values a set of measurands has: ASDU 3 by its information number, ASDU 9 up to nine.
func setSize(inf int) int {
	switch inf {
	case 144:
		return 1
	case 145, 147:
		return 2
	case 146:
		return 4
	}
	return 9
}

// check is why a config cannot be served (the rules core checks, again), or nil.
func (c Config) check() error {
	if err := c.Line.Check(); err != nil {
		return err
	}
	if err := c.Timing.CheckTiming(); err != nil {
		return err
	}
	if c.LinkAddress < 0 || c.LinkAddress > 254 || c.CommonAddress < 0 || c.CommonAddress > 254 {
		return errors.New("the link and common addresses are 0 to 254")
	}
	if c.FunctionType < 1 || c.FunctionType > 255 {
		return errors.New("the main function type is 1 to 255")
	}
	if c.Compatibility != 0 && c.Compatibility != 2 && c.Compatibility != 3 {
		return errors.New("the compatibility level is 2 or 3")
	}
	if d := c.Disturbances; d.Enabled && (d.IntervalMs < 1 || d.IntervalMs > 65 || d.Before < 0 || d.After < 1 || d.Before+d.After > 65535 || d.Trigger == "") {
		return errors.New("the disturbance recorder takes a trigger, an interval of 1 to 65 ms and up to 65535 values")
	}
	seen := map[string]string{}
	for _, p := range c.Points {
		if !contains(carries[p.Kind], p.DataType) {
			return fmt.Errorf("%s: a %s row does not carry a %s tag", p.Path, p.Kind, p.DataType)
		}
		var at string
		switch p.Kind {
		case KindIndication:
			at = fmt.Sprintf("%d/%d", p.Fun, p.Inf)
		case KindMeasurand:
			if p.Position < 1 || p.Position > setSize(p.Inf) {
				return fmt.Errorf("%s: measurand %d of a set of %d", p.Path, p.Position, setSize(p.Inf))
			}
			at = fmt.Sprintf("%d/%d/%d", p.Fun, p.Inf, p.Position)
		case KindGeneric:
			at = fmt.Sprintf("generic/%d/%d", p.Group, p.Entry)
			if p.Group < 0 || p.Group > 255 || p.Entry < 1 || p.Entry > 255 {
				return fmt.Errorf("%s: a generic entry is group 0-255, entry 1-255", p.Path)
			}
		case KindChannel:
			at = fmt.Sprintf("channel/%d", p.Channel)
			if p.Channel < 1 || p.Channel > 255 {
				return fmt.Errorf("%s: a channel is 1-255", p.Path)
			}
		}
		if p.Kind == KindIndication || p.Kind == KindMeasurand {
			if p.Fun < 0 || p.Fun > 255 || p.Inf < 0 || p.Inf > 255 {
				return fmt.Errorf("%s: the function type and information number are 0-255", p.Path)
			}
		}
		if p.Writable && p.Kind != KindIndication && p.Kind != KindGeneric {
			return fmt.Errorf("%s: a %s is not written", p.Path, p.Kind)
		}
		if o, ok := seen[at]; ok {
			return fmt.Errorf("%s clashes with %s at %s", p.Path, o, at)
		}
		seen[at] = p.Path
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
