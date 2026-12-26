// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"time"

	"github.com/mod-bee/modbee-fabric/netprobe"
)

// Config is a watched network's settings.
type Config struct {
	Network netip.Prefix `json:"network"`
	// Routed: the network is behind a router, so this computer has no address in it.
	Routed bool `json:"routed"`
	// EveryS is how often a device is asked, in seconds. With more devices than Rate allows in that time it is less often.
	EveryS int `json:"everyS"`
	// Missed answers in a row make a device offline, Good ones in a row online again.
	Missed int `json:"missed"`
	Good   int `json:"good"`
	// Rate is how many devices are asked in a second; 0: as many as it takes to ask each once in EveryS.
	Rate int `json:"rate"`
	// Never are the addresses and networks nothing is sent to.
	Never []netip.Prefix `json:"never"`

	every time.Duration
}

func or(v, usual, least, most int) int {
	if v == 0 {
		return usual
	}
	return max(least, min(v, most))
}

func parseConfig(s string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		return c, fmt.Errorf("the settings of the network cannot be read: %w", err)
	}
	if !c.Network.IsValid() || !c.Network.Addr().Is4() {
		return c, errors.New("a network is written as 192.168.1.0/24")
	}
	if c.Network.Bits() < 16 {
		return c, errors.New("the network is too large to watch: 192.168.0.0/16 is the largest")
	}
	c.Network = c.Network.Masked()
	c.every = time.Duration(or(c.EveryS, 30, 5, 3600)) * time.Second
	c.Missed, c.Good = or(c.Missed, 3, 1, 20), or(c.Good, 2, 1, 20)
	c.Rate = or(c.Rate, 0, 1, netprobe.MostRate)
	return c, nil
}

// pace is how many devices are asked in a second where there are this many: half as many again as it takes to ask each
// once in its time, as one whose state is in the balance is asked more often.
func (c Config) pace(devices int) int {
	if c.Rate > 0 {
		return c.Rate
	}
	return max(netprobe.UsualRate, min(int(math.Ceil(1.5*float64(devices)/c.every.Seconds())), netprobe.MostRate))
}
