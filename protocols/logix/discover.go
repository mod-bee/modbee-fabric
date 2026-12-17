// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-ethernetip/cip"
	"github.com/otfabric/go-ethernetip/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig is what finding devices asks (edge-contract FIELD_PROTOCOLS 'ethernet-ip' discovery fields): where
// the ListIdentity request goes — a broadcast address (this subnet's, or a directed one of another), or one device.
type DiscoverConfig struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
}

// window is how long a discovery collects answers: a few seconds, less when the request ends sooner.
func window(ctx context.Context) time.Duration {
	w := 3 * time.Second
	if d, ok := ctx.Deadline(); ok {
		w = min(w, time.Until(d)/2)
	}
	return max(w, 500*time.Millisecond)
}

// Discover sends one ListIdentity datagram and streams each device that answers as the connection settings that reach
// it, named by its product name: a Rockwell controller (or a 1756 chassis' communication module) as a Logix or a
// Micro800, anything else as a CIP device.
func (p Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	addr := strings.TrimSpace(c.Address)
	if addr == "" {
		addr = "255.255.255.255"
	}
	if net.ParseIP(addr) == nil {
		return fmt.Errorf("%q is not an IP address (a broadcast address, or a device's)", addr)
	}
	if c.Port == 0 {
		c.Port = 44818
	}
	devs, err := client.Discover(ctx, client.DiscoverOptions{Address: net.JoinHostPort(addr, strconv.Itoa(c.Port)), Wait: window(ctx)})
	if err != nil {
		return err
	}
	for _, d := range devs {
		id := d.Identity.Identity
		host := d.Addr.Addr().Unmap().String()
		port := c.Port
		if d.Identity.Socket.Port != 0 {
			port = int(d.Identity.Socket.Port)
		}
		cfg := map[string]any{"host": host, "port": port, "controller": controllerOf(id)}
		if cfg["controller"] == "logix" {
			cfg["path"] = "1,0"
		}
		js, _ := json.Marshal(cfg)
		dev := &pb.DiscoveredDevice{Name: strings.TrimSpace(id.ProductName), ConfigJson: string(js)}
		if dev.Name == "" {
			drv.Named(dev, drv.Say("CIP device at {host}", "host", host))
		}
		desc := drv.Say("{vendor}, {type}, product code {code}, revision {revision}, serial {serial}, at {host}:{port}",
			"vendor", cip.VendorName(id.VendorID), "type", id.DeviceType, "code", id.ProductCode, "revision", id.Revision,
			"serial", fmt.Sprintf("%08X", id.SerialNumber), "host", host, "port", port)
		if err := send(drv.Found(dev, desc, drv.Say("ListIdentity to {address}", "address", addr))); err != nil {
			return err
		}
	}
	return nil
}

// Device types of the CIP Identity object that say what a found device is.
const (
	rockwell             = 1
	deviceCommAdapter    = 12
	deviceProgrammableLC = 14
)

// controllerOf is how a found device is reached: a Micro800 (product names 2080-…), a Logix controller or a 1756
// chassis' communication module (the controller along route 1,0), or another CIP device.
func controllerOf(id cip.Identity) string {
	name := strings.TrimSpace(id.ProductName)
	switch {
	case id.VendorID != rockwell:
		return "device"
	case strings.HasPrefix(name, "2080"):
		return "micro800"
	case id.DeviceType == deviceProgrammableLC, id.DeviceType == deviceCommAdapter && strings.HasPrefix(name, "1756"):
		return "logix"
	}
	return "device"
}
