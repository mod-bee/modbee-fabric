// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/otfabric/go-profinet/dcp"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/gsdml"
)

// Config is a PROFINET connection's settings (edge-contract FIELD_PROTOCOLS.profinet): one IO device the gateway
// controls, found on a network interface by its station name, laid out by its GSDML file and the modules chosen
// from it.
type Config struct {
	Interface   string `json:"interface"`
	StationName string `json:"stationName"`
	// MAC finds the device by its MAC address and gives it StationName (a new device has no name yet).
	MAC string `json:"mac"`
	// IP is the device's address; blank keeps the address the device has. AssignIP sets it by DCP when it differs.
	IP        string `json:"ip"`
	Netmask   string `json:"netmask"`
	Gateway   string `json:"gateway"`
	AssignIP  *bool  `json:"assignIp"`
	Permanent bool   `json:"permanent"`
	// GSDML is the device's GSDML file and Layout what is chosen from it (none: its first device access point with
	// its default modules and parameters).
	GSDML  string  `json:"gsdml"`
	Layout *Layout `json:"layout"`
	// The cycle: the update time (send clock 1 ms × reduction ratio), the watchdog and data hold in cycles.
	UpdateTimeMs   int    `json:"updateTimeMs"`
	WatchdogFactor int    `json:"watchdogFactor"`
	DataHoldFactor int    `json:"dataHoldFactor"`
	Startup        string `json:"startup"` // legacy (RT_CLASS_1) or advanced (RT_CLASS_2)
	RejectDCPSet   bool   `json:"rejectDcpSet"`
	TimeoutMs      int    `json:"timeoutMs"`
	ConnectMs      int    `json:"connectTimeoutMs"`
}

// Layout is the device access point chosen from the GSDML file (blank: the first), what is plugged in each slot
// (none: the file's default configuration) and the parameter record fields set (the others keep their defaults).
type Layout struct {
	DAP        string                  `json:"dap"`
	Modules    []SlotChoice            `json:"modules"`
	Parameters []gsdml.ParameterValues `json:"parameters"`
}

// SlotChoice is the module plugged in a slot and, for a module with configurable submodules, the submodule chosen
// for a subslot ("" leaves it empty).
type SlotChoice struct {
	Slot       uint16          `json:"slot"`
	Module     string          `json:"module"`
	Submodules []SubslotChoice `json:"submodules,omitempty"`
}

type SubslotChoice struct {
	Subslot   uint16 `json:"subslot"`
	Submodule string `json:"submodule"`
}

const (
	defaultUpdateMs = 4
	defaultWatchdog = 10
	defaultTimeout  = 5 * time.Second
	defaultConnect  = 15 * time.Second
	sendClock1ms    = 32 // send clock factor: 32 × 31.25 µs
)

// The update times a person picks: the reduction ratios of a 1 ms send clock the standard allows for RT_CLASS_1/2.
var updateTimes = []int{1, 2, 4, 8, 16, 32, 64, 128, 256, 512}

func configOf(configJSON string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	return c, c.check()
}

func (c Config) check() error {
	if strings.TrimSpace(c.Interface) == "" {
		return errors.New("the network interface the device is on is required (ip link show lists them)")
	}
	if err := dcp.ValidateStationName(c.StationName); err != nil {
		return fmt.Errorf("station name %q: %w", c.StationName, err)
	}
	if c.MAC != "" {
		if _, err := c.mac(); err != nil {
			return err
		}
	}
	if _, err := c.suite(); err != nil {
		return err
	}
	if strings.TrimSpace(c.GSDML) == "" {
		return errors.New("the device's GSDML file is required: it lays out its modules and their data")
	}
	if c.UpdateTimeMs != 0 && !contains(updateTimes, c.UpdateTimeMs) {
		return fmt.Errorf("the update time %d ms is not one of 1, 2, 4 … 512 ms", c.UpdateTimeMs)
	}
	if c.WatchdogFactor < 0 || c.WatchdogFactor > 255 || c.DataHoldFactor < 0 || c.DataHoldFactor > 255 {
		return errors.New("the watchdog and data hold are 1 to 255 cycles (0: 10)")
	}
	if c.Startup != "" && c.Startup != "legacy" && c.Startup != "advanced" {
		return fmt.Errorf("startup %q is not legacy or advanced", c.Startup)
	}
	if c.TimeoutMs < 0 || c.ConnectMs < 0 {
		return errors.New("the timeouts are 0 or more")
	}
	return nil
}

func contains(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func (c Config) mac() (ethernet.MAC, error) {
	m, err := ethernet.ParseMAC(strings.ReplaceAll(strings.TrimSpace(c.MAC), "-", ":"))
	if err != nil {
		return m, fmt.Errorf("MAC address %q: %w", c.MAC, err)
	}
	return m, nil
}

// suite is the device's IP settings (zero: the device keeps its own).
func (c Config) suite() (dcp.IPSuite, error) {
	var s dcp.IPSuite
	if strings.TrimSpace(c.IP) == "" {
		return s, nil
	}
	ip, bits, found := strings.Cut(strings.TrimSpace(c.IP), "/")
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is4() {
		return s, fmt.Errorf("IP address %q is not an IPv4 address", c.IP)
	}
	s.Addr = a
	mask := strings.TrimSpace(c.Netmask)
	switch {
	case found:
		p, err := netip.ParsePrefix("0.0.0.0/" + bits)
		if err != nil {
			return s, fmt.Errorf("IP address %q: the prefix length is 0 to 32", c.IP)
		}
		s.Mask = prefixMask(p.Bits())
	case mask == "":
		s.Mask = netip.MustParseAddr("255.255.255.0")
	default:
		m, err := netip.ParseAddr(mask)
		if err != nil || !m.Is4() {
			return s, fmt.Errorf("subnet mask %q is not an IPv4 mask", c.Netmask)
		}
		s.Mask = m
	}
	s.Gateway = netip.MustParseAddr("0.0.0.0")
	if g := strings.TrimSpace(c.Gateway); g != "" {
		a, err := netip.ParseAddr(g)
		if err != nil || !a.Is4() {
			return s, fmt.Errorf("gateway %q is not an IPv4 address", c.Gateway)
		}
		s.Gateway = a
	}
	return s, nil
}

func prefixMask(bits int) netip.Addr {
	var m uint32
	if bits > 0 {
		m = ^uint32(0) << (32 - bits)
	}
	return netip.AddrFrom4([4]byte{byte(m >> 24), byte(m >> 16), byte(m >> 8), byte(m)})
}

func (c Config) assignIP() bool { return c.AssignIP == nil || *c.AssignIP }

func (c Config) reductionRatio() uint16 {
	if c.UpdateTimeMs == 0 {
		return defaultUpdateMs
	}
	return uint16(c.UpdateTimeMs)
}

func (c Config) watchdog() uint16 {
	if c.WatchdogFactor == 0 {
		return defaultWatchdog
	}
	return uint16(c.WatchdogFactor)
}

func (c Config) dataHold() uint16 {
	if c.DataHoldFactor == 0 {
		return c.watchdog()
	}
	return uint16(c.DataHoldFactor)
}

func (c Config) timeout() time.Duration {
	if c.TimeoutMs == 0 {
		return defaultTimeout
	}
	return time.Duration(c.TimeoutMs) * time.Millisecond
}

func (c Config) connectTimeout() time.Duration {
	if c.ConnectMs == 0 {
		return defaultConnect
	}
	return time.Duration(c.ConnectMs) * time.Millisecond
}
