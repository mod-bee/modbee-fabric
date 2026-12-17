// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// App is what an IEC 101 or IEC 104 connection runs on its own and how its writes command (edge-contract
// iecStationFunctions), part of each standard's config bag.
type App struct {
	// InterrogateS repeats the general interrogation this often (seconds; 0: only on connecting and when a station
	// initialises).
	InterrogateS int `json:"interrogateS"`
	// CounterS runs a counter interrogation on connecting and this often (seconds; 0: never on its own).
	CounterS      int    `json:"counterS"`
	CounterFreeze string `json:"counterFreeze"` // read, freeze, freeze-reset, reset
	CounterGroup  int    `json:"counterGroup"`  // 1 to 4; 0 is the general request
	// ClockSync sets each station's clock: off, connect (on connecting and when a station initialises) or periodic.
	ClockSync  string `json:"clockSync"`
	ClockSyncS int    `json:"clockSyncS"`
	// ClockDelay measures the line's delay and sends it before each clock synchronisation (a station that serves the
	// delay acquisition).
	ClockDelay bool `json:"clockDelay"`

	// Control is how a command is sent unless its point says: direct, or select-execute (select before operate).
	Control string `json:"control"`
	// CommandTime sends commands with a time tag (C_SC_TA_1…) unless a point says.
	CommandTime bool `json:"commandTime"`

	// TimeZone is the zone of the station's time tags (an IANA name); empty is UTC, the standard's.
	TimeZone  string `json:"timeZone"`
	TimeoutMs int    `json:"timeoutMs"`
}

// defaultTimeout: how long the station has to answer when the connection sets none.
const defaultTimeout = 5 * time.Second

func (c App) timeout() time.Duration {
	if c.TimeoutMs > 0 {
		return time.Duration(c.TimeoutMs) * time.Millisecond
	}
	return defaultTimeout
}

// Timeout is how long one request may take.
func (c App) Timeout() time.Duration { return c.timeout() }

func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// Location is the zone of the station's time tags.
func (c App) Location() (*time.Location, error) {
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

// freeze is the counter interrogation's freeze qualifier (FRZ).
func (c App) freeze() (uint8, error) {
	switch c.CounterFreeze {
	case "", "read":
		return asdu.FreezeRead, nil
	case "freeze":
		return asdu.FreezeWithoutReset, nil
	case "freeze-reset":
		return asdu.FreezeWithReset, nil
	case "reset":
		return asdu.FreezeResetOnly, nil
	}
	return 0, fmt.Errorf("no counter mode %q (read, freeze, freeze-reset or reset)", c.CounterFreeze)
}

// counterRequest is the counter interrogation's request qualifier (RQT): a group 1 to 4, or the general request.
func counterRequest(group int) (uint8, error) {
	switch {
	case group == 0:
		return asdu.CounterGeneral, nil
	case group >= 1 && group <= 4:
		return uint8(group), nil
	}
	return 0, fmt.Errorf("a counter group is 1 to 4 (%d)", group)
}

// Check is why the settings cannot run, or nil.
func (c App) Check() error {
	if _, err := c.freeze(); err != nil {
		return err
	}
	if _, err := counterRequest(c.CounterGroup); err != nil {
		return err
	}
	switch c.ClockSync {
	case "", "off", "connect", "periodic":
	default:
		return fmt.Errorf("no clock synchronisation %q (off, connect or periodic)", c.ClockSync)
	}
	switch c.Control {
	case "", "direct", "select-execute":
	default:
		return fmt.Errorf("no control %q (direct or select-execute)", c.Control)
	}
	if _, err := c.Location(); err != nil {
		return err
	}
	return nil
}
