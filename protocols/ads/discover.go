// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/otfabric/go-ads/discovery"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig: one address to ask instead of everybody on this machine's networks (a controller behind a router, a
// network's own broadcast address).
type DiscoverConfig struct {
	Address string `json:"address"`
}

const (
	searchTime = 3 * time.Second
	// oldAmsPort is the first PLC runtime of TwinCAT 2.
	oldAmsPort = 801
)

// Discover asks for Beckhoff controllers on the network (UDP 48899) and sends each that answers as the settings that
// reach it.
func (*Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	to := []string{strings.TrimSpace(c.Address)}
	if to[0] == "" {
		var err error
		if to, err = discovery.Broadcasts(); err != nil {
			return err
		}
		if len(to) == 0 {
			return nil
		}
	}
	wait := searchTime
	if ms := req.GetTimeoutMs(); ms > 0 {
		wait = time.Duration(ms) * time.Millisecond
	}
	found, err := discovery.Search(ctx, to, discovery.WithTimeout(wait))
	if err != nil && len(found) == 0 {
		return err
	}
	for _, d := range found {
		port := defaultAmsPort
		if d.Version.Major == 2 {
			port = oldAmsPort
		}
		host := d.Remote.Addr().Unmap().String()
		js, err := json.Marshal(map[string]any{"host": host, "targetAmsNetId": d.Addr.NetID.String(), "targetAmsPort": port})
		if err != nil {
			return err
		}
		out := &pb.DiscoveredDevice{Name: strings.TrimSpace(d.Name), ConfigJson: string(js), Via: net.JoinHostPort(host, "48899")}
		if out.Name == "" {
			drv.Named(out, drv.Say("Beckhoff controller at {address}", "address", host))
		}
		desc := drv.Say("TwinCAT {version}, AMS {netId}", "version", d.Version.String(), "netId", d.Addr.NetID.String())
		if err := send(drv.Found(out, desc, drv.Words{})); err != nil {
			return err
		}
	}
	return nil
}
