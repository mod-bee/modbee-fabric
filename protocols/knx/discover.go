// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knx

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-knx/discovery"
	"github.com/otfabric/go-knx/knxnetip"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig is what discovery starts from (edge-contract FIELD_PROTOCOLS 'knx' discovery fields): the network
// interface the search goes out on, and - for an interface a multicast search does not reach - its address, asked
// directly.
type DiscoverConfig struct {
	LocalInterface string `json:"localInterface"`
	Host           string `json:"host"`
}

// searchWindow is how long a search collects answers: a few seconds, less when the request ends sooner.
func searchWindow(ctx context.Context) time.Duration {
	w := 3 * time.Second
	if d, ok := ctx.Deadline(); ok {
		w = min(w, time.Until(d)/2)
	}
	return max(w, 500*time.Millisecond)
}

// Discover sends a KNXnet/IP search (multicast, or to one address) and streams each interface and router that answers
// as the connection settings that reach it: tunnelling over UDP when it tunnels (TCP noted when it offers it), routing
// when it only routes, a keyring asked for when it is secured.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	opts := []discovery.Option{discovery.WithTimeout(searchWindow(ctx))}
	ifName, ifIP, err := interfaceOf(c.LocalInterface)
	if err != nil {
		return err
	}
	if ifName != "" {
		opts = append(opts, discovery.WithInterface(ifName))
	}
	if ifIP != "" {
		opts = append(opts, discovery.WithLocalAddr(ifIP))
	}
	via := drv.Say("multicast search")
	if h := strings.TrimSpace(c.Host); h != "" {
		if _, _, err := net.SplitHostPort(h); err != nil {
			h = net.JoinHostPort(h, "3671")
		}
		opts = append(opts, discovery.WithUnicast(h))
		via = drv.Say("search of {host}", "host", h)
	}
	found, err := discovery.Search(ctx, opts...)
	if err != nil {
		return err
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Endpoint().String() < found[j].Endpoint().String() })
	for _, r := range found {
		if err := send(discovered(r, via)); err != nil {
			return err
		}
	}
	return nil
}

// discovered is a search answer as the connection settings that reach it.
func discovered(r discovery.Result, via drv.Words) *pb.DiscoveredDevice {
	d, at, svc := r.Device(), r.Endpoint(), r.Services()
	tunnelling, tunnels := svc.Version(knxnetip.FamilyTunnelling)
	_, routes := svc.Version(knxnetip.FamilyRouting)
	_, secured := svc.Version(knxnetip.FamilySecurity)
	cfg := map[string]any{"host": at.Addr().String(), "port": int(at.Port())}
	var offers []string
	core, _ := svc.Version(knxnetip.FamilyCore)
	switch {
	case tunnels && core >= 2:
		cfg["transport"] = transportUDP
		offers = append(offers, fmt.Sprintf("tunnelling v%d over UDP and TCP", tunnelling))
	case tunnels:
		cfg["transport"] = transportUDP
		offers = append(offers, "tunnelling over UDP")
	case routes:
		cfg = map[string]any{"transport": transportRouting}
		if d.Multicast.IsValid() && !d.Multicast.IsUnspecified() {
			cfg["multicastGroup"] = d.Multicast.String()
		}
	}
	if routes {
		offers = append(offers, "routing")
	}
	if secured {
		cfg["security"] = securityKeyring
		offers = append(offers, "KNX IP Secure")
	}
	js, _ := json.Marshal(cfg)
	own := strings.TrimSpace(strings.TrimRight(d.Name, "\x00"))
	vals := []any{"name", own, "address", net.JoinHostPort(at.Addr().String(), strconv.Itoa(int(at.Port()))), "knx", d.Address, "medium", d.Medium}
	dev := &pb.DiscoveredDevice{Name: own, ConfigJson: string(js)}
	var desc drv.Words
	switch {
	case own == "":
		drv.Named(dev, drv.Say("KNXnet/IP gateway"))
		desc = drv.Say("KNXnet/IP gateway at {address}, KNX {knx}, {medium}", vals...)
		if len(offers) > 0 {
			desc = drv.Say("KNXnet/IP gateway at {address}, KNX {knx}, {medium}; offers {offers}", append(vals, "offers", strings.Join(offers, ", "))...)
		}
	case len(offers) > 0:
		desc = drv.Say("KNXnet/IP {name} at {address}, KNX {knx}, {medium}; offers {offers}", append(vals, "offers", strings.Join(offers, ", "))...)
	default:
		desc = drv.Say("KNXnet/IP {name} at {address}, KNX {knx}, {medium}", vals...)
	}
	return drv.Found(dev, desc, via)
}
