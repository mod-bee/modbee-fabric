// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig: the discovery server to ask (a host, its Local Discovery Server on 4840, or an opc.tcp URL of a
// discovery server or of any server, which answers FindServers for itself).
type DiscoverConfig struct {
	DiscoveryURL string `json:"discoveryUrl"`
}

// Discover asks a discovery server which servers it knows — those registered with it (FindServers) and those its
// multicast extension found on the network (FindServersOnNetwork) — and streams each one as the connection settings
// of its most secure endpoint the gateway speaks.
func (p *Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	host := strings.TrimSpace(c.DiscoveryURL)
	if host == "" {
		host = "localhost"
	}
	res, err := opcua.DiscoverServers(ctx, host)
	if err != nil {
		return fmt.Errorf("the discovery server at %s: %w", opcua.DiscoveryURL(host), err)
	}
	type found struct {
		name, url string
		via       drv.Words
	}
	var all []found
	seen := map[string]bool{}
	add := func(name, u string, via drv.Words) {
		if u != "" && !seen[u] {
			seen[u] = true
			all = append(all, found{name, u, via})
		}
	}
	for _, s := range res.Servers {
		if s.ApplicationType == ua.ApplicationTypeDiscoveryServer {
			continue
		}
		name := s.ApplicationURI
		if s.ApplicationName != nil && s.ApplicationName.Text != "" {
			name = s.ApplicationName.Text
		}
		add(name, discoveryURLOf(s.DiscoveryURLs), drv.Say("FindServers at {server}", "server", res.DiscoveryServerURL))
	}
	for _, s := range res.ServersOnNetwork {
		add(s.ServerName, s.DiscoveryURL, drv.Say("multicast (FindServersOnNetwork at {server})", "server", res.DiscoveryServerURL))
	}
	sort.Slice(all, func(i, j int) bool { return all[i].url < all[j].url })
	for _, f := range all {
		d := &pb.DiscoveredDevice{Name: f.name}
		var desc drv.Words
		cfg := map[string]any{"endpointUrl": f.url}
		if eps, err := opcua.GetEndpoints(ctx, f.url); err == nil {
			if ep := mostSecure(eps); ep != nil {
				cfg["endpointUrl"] = ep.EndpointURL
				cfg["securityPolicy"] = ep.SecurityPolicyURI[strings.LastIndex(ep.SecurityPolicyURI, "#")+1:]
				if cfg["securityPolicy"] != "None" {
					cfg["securityMode"] = strings.TrimPrefix(ep.SecurityMode.String(), "MessageSecurityMode")
				}
			}
			desc = drv.Say("offers {endpoints}", "endpoints", offeredEndpoints(eps))
		} else {
			desc = drv.Say("its endpoints could not be read: {error}", "error", err.Error())
		}
		b, _ := json.Marshal(cfg)
		d.ConfigJson = string(b)
		if err := send(drv.Found(d, desc, f.via)); err != nil {
			return err
		}
	}
	return nil
}

func discoveryURLOf(urls []string) string {
	for _, u := range urls {
		if strings.HasPrefix(u, "opc.tcp://") {
			return u
		}
	}
	if len(urls) > 0 {
		return urls[0]
	}
	return ""
}

// mostSecure is the endpoint with the highest security level among those of a policy the gateway speaks.
func mostSecure(eps []*ua.EndpointDescription) *ua.EndpointDescription {
	var best *ua.EndpointDescription
	for _, ep := range eps {
		p := ep.SecurityPolicyURI[strings.LastIndex(ep.SecurityPolicyURI, "#")+1:]
		if !knownPolicy(p) || transportProfile(ep.EndpointURL, "") == "" {
			continue
		}
		if best == nil || ep.SecurityLevel > best.SecurityLevel {
			best = ep
		}
	}
	return best
}
