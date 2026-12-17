// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
)

// Config is an IEC 103 connection's config bag (edge-contract FIELD_PROTOCOLS 'iec-103').
type Config struct {
	// Line is the serial line: a port on the gateway or a serial server.
	iec60870.Line
	// LinkTiming is the link's answer time, retries, poll pause and frame gap.
	iec60870.LinkTiming

	// LinkAddress is the relay's link address (0 to 254); CommonAddress its ASDU address (absent: the link address).
	LinkAddress   int  `json:"linkAddress"`
	CommonAddress *int `json:"commonAddress"`
	// LinkReset starts the link with a reset of the communication unit (cu, the default) or of the frame count bit (fcb).
	LinkReset string `json:"linkReset"`
	// What follows each start of the link: the clock set and a general interrogation (both unless false), and a
	// general interrogation of the generic data.
	StartClockSync            *bool `json:"startClockSync"`
	StartInterrogation        *bool `json:"startInterrogation"`
	StartGenericInterrogation bool  `json:"startGenericInterrogation"`
	// InterrogateS and ClockSyncS repeat the general interrogation and the clock setting (seconds; 0: on start only);
	// BroadcastClock sends the periodic clock setting to every relay on the line, unanswered.
	InterrogateS   int  `json:"interrogateS"`
	ClockSyncS     int  `json:"clockSyncS"`
	BroadcastClock bool `json:"broadcastClock"`
	TimeoutMs      int  `json:"timeoutMs"`
	// DisturbanceTimeoutS bounds the transfer of one recorded disturbance (seconds; default 300).
	DisturbanceTimeoutS int `json:"disturbanceTimeoutS"`
	// TimeZone is the zone of the relay's time tags (an IANA name); empty is UTC.
	TimeZone string `json:"timeZone"`
}

// The defaults of the settings a connection leaves out.
const (
	defaultTimeout     = 10 * time.Second
	defaultDisturbance = 300 * time.Second
)

func (c Config) timeout() time.Duration {
	if c.TimeoutMs > 0 {
		return time.Duration(c.TimeoutMs) * time.Millisecond
	}
	return defaultTimeout
}

func (c Config) disturbanceTimeout() time.Duration {
	if c.DisturbanceTimeoutS > 0 {
		return time.Duration(c.DisturbanceTimeoutS) * time.Second
	}
	return defaultDisturbance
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

// client is the library's control system config for these settings (its Handler and OnState are the caller's).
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
	if c.LinkAddress < 0 || c.LinkAddress > 254 {
		return client.Config{}, errors.New("the relay's link address is 0 to 254")
	}
	cfg := client.Config{Link: c.Link(), LinkAddr: uint8(c.LinkAddress), PollInterval: c.Poll(), RequestTimeout: c.timeout(), Location: loc}
	if c.CommonAddress != nil {
		if *c.CommonAddress < 0 || *c.CommonAddress > 254 {
			return client.Config{}, errors.New("the relay's common address is 0 to 254")
		}
		cfg.CommonAddr = uint8(*c.CommonAddress)
	}
	switch c.LinkReset {
	case "", "cu":
	case "fcb":
		cfg.ResetFCB = true
	default:
		return client.Config{}, fmt.Errorf("no link start %q (cu or fcb)", c.LinkReset)
	}
	cfg.NoInitTimeSync = c.StartClockSync != nil && !*c.StartClockSync
	cfg.NoInitGI = c.StartInterrogation != nil && !*c.StartInterrogation
	if c.InterrogateS < 0 || c.ClockSyncS < 0 || c.DisturbanceTimeoutS < 0 {
		return client.Config{}, errors.New("the periods are not negative")
	}
	return cfg, nil
}
