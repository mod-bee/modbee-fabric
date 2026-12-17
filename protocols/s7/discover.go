// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/otfabric/go-s7comm/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig: the network to scan for S7 CPUs, as an IPv4 CIDR (192.168.0.0/24, at most a /12).
type DiscoverConfig struct {
	Network string `json:"network"`
}

// Discover scans a network for hosts that answer S7comm on port 102, trying the usual racks and slots on each, and
// streams each CPU found as the connection settings that reach it, named by its module when it says.
func (p Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	network := strings.TrimSpace(c.Network)
	if network == "" {
		return errors.New("set the network to scan (192.168.0.0/24)")
	}
	if !strings.Contains(network, "/") {
		network += "/32"
	}
	found, err := client.Discover(ctx, network, client.WithDiscoverSafetyMode(client.SafetyConservative))
	if err != nil {
		return err
	}
	for _, d := range found {
		if !d.IsS7 {
			continue
		}
		cfg := map[string]any{"host": d.IP, "port": d.Port, "rack": d.Rack, "slot": d.Slot}
		js, _ := json.Marshal(cfg)
		dev := &pb.DiscoveredDevice{Name: p.nameOf(ctx, string(js)), ConfigJson: string(js), Via: network}
		if dev.Name == "" {
			drv.Named(dev, drv.Say("S7 CPU at {address}", "address", d.IP))
		}
		desc := drv.Say("Rack {rack}, slot {slot}, PDU {pdu} bytes", "rack", d.Rack, "slot", d.Slot, "pdu", d.PDUSize)
		if err := send(drv.Found(dev, desc, drv.Words{})); err != nil {
			return err
		}
	}
	return nil
}

// nameOf: the CPU's module name or type, "" when it does not say.
func (p Protocol) nameOf(ctx context.Context, configJSON string) string {
	c, err := p.Dial(ctx, configJSON)
	if err != nil {
		return ""
	}
	defer func() { _ = c.Close() }()
	id, err := c.(*conn).cl.Identify(ctx)
	if err != nil || id == nil {
		return ""
	}
	for _, s := range []string{id.ModuleName, id.ModuleType, id.SystemName} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}
