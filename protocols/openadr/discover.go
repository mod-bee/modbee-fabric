// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/discovery"
)

// Discover finds the VTNs that announce themselves on the gateway's networks (DNS-SD over multicast DNS,
// _openadr3._tcp): each as a connection's settings to start from.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var o struct {
		Seconds int `json:"seconds"`
	}
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			return fmt.Errorf("the discovery's settings: %w", err)
		}
	}
	wait := 3 * time.Second
	if o.Seconds > 0 {
		wait = time.Duration(min(o.Seconds, 30)) * time.Second
	}
	vtns, err := discovery.Browse(ctx, discovery.Options{Timeout: wait})
	if err != nil {
		return err
	}
	for _, v := range vtns {
		cfg := map[string]any{"url": reachable(v)}
		if strings.HasPrefix(v.Version, "3.0") {
			cfg["version"] = string(oadr.Version301)
		}
		raw, _ := json.Marshal(cfg)
		at := []any{"version", v.Version, "host", v.Host, "programs", strings.Join(v.ProgramNames, ", ")}
		var desc drv.Words
		switch {
		case len(v.ProgramNames) > 0 && v.RequiresAuth:
			desc = drv.Say("OpenADR {version} at {host}, programs {programs}", at...)
		case len(v.ProgramNames) > 0:
			desc = drv.Say("OpenADR {version} at {host}, programs {programs}, no token asked", at...)
		case v.RequiresAuth:
			desc = drv.Say("OpenADR {version} at {host}", at[:4]...)
		default:
			desc = drv.Say("OpenADR {version} at {host}, no token asked", at[:4]...)
		}
		if err := send(drv.Found(&pb.DiscoveredDevice{Name: v.Instance, ConfigJson: string(raw)}, desc, drv.Words{})); err != nil {
			return err
		}
	}
	return nil
}

// reachable is the VTN's URL as the gateway reaches it. A .local name is resolved by multicast DNS, which a gateway's
// resolver may not do: its URL names the first address the VTN announced instead (the name is in the description).
func reachable(v discovery.VTN) string {
	raw := v.URL()
	u, err := url.Parse(raw)
	if err != nil || !strings.HasSuffix(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), ".local") || len(v.Addrs) == 0 {
		return raw
	}
	addr := v.Addrs[0]
	for _, a := range v.Addrs {
		if a.Is4() {
			addr = a
			break
		}
	}
	host := addr.String()
	if p := u.Port(); p != "" {
		host = net.JoinHostPort(host, p)
	} else if addr.Is6() {
		host = "[" + host + "]"
	}
	u.Host = host
	return strings.TrimSuffix(u.String(), "/")
}
