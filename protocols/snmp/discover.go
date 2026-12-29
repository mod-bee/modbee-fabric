// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package snmp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"sync"

	"github.com/mod-bee/modbee-fabric/netprobe"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig names the devices asked and the credentials they are asked with, a connection's own.
type DiscoverConfig struct {
	Config
	// Range are networks, ranges and addresses with commas between.
	Range string `json:"range"`
	// Rate is how many are asked in a second.
	Rate int `json:"rate"`
	// Never are the addresses and networks nothing is sent to.
	Never []netip.Prefix `json:"never"`
}

const hostsMost = 1024

// Discover asks each device named whether it answers SNMP with these credentials, one question each, no faster than the
// network tools ask. It never tries a community or a user of its own.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if err := json.Unmarshal([]byte(req.GetConfigJson()), &c); err != nil {
		return fmt.Errorf("the settings of the search: %w", err)
	}
	spans, err := netprobe.ParseRanges(c.Range)
	if err != nil {
		return err
	}
	addrs, all := netprobe.Addresses(spans, hostsMost)
	if all == 0 {
		return errors.New("say where to look: a network such as 192.168.1.0/24")
	}
	if all > hostsMost {
		return &drv.Problem{Key: "search-range", Values: map[string]string{"count": strconv.FormatUint(all, 10), "most": strconv.Itoa(hostsMost)},
			Err: fmt.Errorf("the range has %d addresses, and one search asks at most %d: search a part of it", all, hostsMost)}
	}
	c.Host = addrs[0].String()
	if _, err := c.client(); err != nil {
		return err
	}
	budget := netprobe.NewBudget()
	budget.SetNever(c.Never)
	if c.Rate > 0 {
		for _, a := range addrs {
			budget.SetRate(netip.PrefixFrom(a, 24), c.Rate)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var failed error
	var wg sync.WaitGroup
	for _, a := range addrs {
		wg.Go(func() {
			done, err := budget.Take(ctx, a)
			if err != nil {
				return
			}
			d := c.ask(ctx, a)
			done()
			if d == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if failed == nil {
				if failed = send(d); failed != nil {
					cancel()
				}
			}
		})
	}
	wg.Wait()
	return failed
}

// ask is what one device says of itself, nil when it does not answer.
func (c DiscoverConfig) ask(ctx context.Context, a netip.Addr) *pb.DiscoveredDevice {
	one := c.Config
	one.Host = a.String()
	if one.TimeoutMs <= 0 {
		one.TimeoutMs = 1500
	}
	l, err := one.open(ctx)
	if err != nil {
		return nil
	}
	defer l.close()
	// The first is asked once; what answered it gets the usual second try.
	l.g.Retries = 0
	got, err := l.get(ctx, sysDescr, sysName, sysObjectID)
	if err != nil || len(got) == 0 {
		return nil
	}
	l.g.Retries = 1
	more, _ := l.get(ctx, dot1dBaseNumPorts, dot1dBaseBridgeAddress, lldpLastChange, ifNumber)
	ports := whole(more[dot1dBaseNumPorts])
	_, tells := more[lldpLastChange]
	if ports == 0 && tells {
		// A switch that does not count them: its interfaces, a few more than its ports.
		ports = whole(more[ifNumber])
	}
	v := []any{"about", said(got[sysDescr]), "ports", strconv.Itoa(ports), "object", said(got[sysObjectID])}
	if tells {
		v = append(v, "neighbours", "yes")
	}
	if b, ok := octets(more[dot1dBaseBridgeAddress]); ok {
		v = append(v, "mac", hardware(b))
	}
	settings := map[string]any{"host": one.Host}
	if c.Port > 0 {
		settings["port"] = c.Port
	}
	js, _ := json.Marshal(settings)
	d := &pb.DiscoveredDevice{Name: said(got[sysName]), ConfigJson: string(js)}
	if d.Name == "" {
		drv.Named(d, drv.Say("Device at {address}", "address", one.Host))
	}
	return drv.Found(d, drv.Say("{about}", v...), drv.Say("SNMP"))
}
