// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// monitored is what a monitored item reports to: its point, and for an events point its options.
type monitored struct {
	itemID uint32
	events *tagOptions
	key    string
}

// Subscribe makes one subscription for a scan class: a monitored item per value point (its attribute and index
// range, sampling interval, queue and data-change filter) and per events point (its event filter; condition points
// get the retained conditions again by a ConditionRefresh). A history point is read at the period; a method point
// reports the outputs of each call.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	interval := time.Duration(periodMs) * time.Millisecond
	if c.cfg.PublishingIntervalMs > 0 {
		interval = time.Duration(c.cfg.PublishingIntervalMs) * time.Millisecond
	}
	sctx, cancel := context.WithCancel(ctx)
	var stops []func()
	stopAll := func() {
		cancel()
		for _, s := range stops {
			s()
		}
	}
	var native, history []*pb.Item
	for _, it := range items {
		switch o := c.options(it); o.Mode {
		case modeMethod:
			stops = append(stops, c.local.listen(localKey(it), it.GetItemId(), report))
		case modeHistory, modeQuery, modeFX:
			history = append(history, it)
		default:
			native = append(native, it)
		}
	}
	if len(history) > 0 {
		go c.pollHistory(sctx, history, periodMs, report)
	}
	if len(native) == 0 {
		return stopAll, nil
	}
	ch := make(chan *opcua.PublishNotificationData, 256)
	sub, err := c.c.Subscribe(sctx, &opcua.SubscriptionParameters{Interval: interval}, ch)
	if err != nil {
		stopAll()
		return nil, err
	}
	stops = append(stops, func() { _ = sub.Cancel(context.Background()) })
	handles := map[uint32]monitored{}
	var bad []*pb.Value
	refresh := false
	created := map[string]uint32{}   // a value point's address → its monitored item
	triggered := map[string]*links{} // a triggering node's address → what it triggers
	triggers := map[string]bool{}    // the addresses points name as their triggeredBy
	for _, it := range native {
		if t := strings.TrimSpace(c.options(it).TriggeredBy); t != "" {
			triggers[t] = true
		}
	}
	for start := 0; start < len(native); start += c.lim.monitor {
		var reqs []*ua.MonitoredItemCreateRequest
		var ids []uint32
		var points []*pb.Item
		for i, it := range native[start:min(start+c.lim.monitor, len(native))] {
			n, err := c.nodeID(ctx, it.GetAddress())
			if err != nil {
				bad = append(bad, drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli()))
				continue
			}
			h := uint32(start + i + 1)
			o := c.options(it)
			var r *ua.MonitoredItemCreateRequest
			if o.Mode == modeEvents {
				r = eventItem(n, h, o)
				handles[h] = monitored{itemID: it.GetItemId(), events: o, key: localKey(it)}
				refresh = refresh || ((o.Events == "" || o.Events == "conditions") && (o.Refresh == nil || *o.Refresh))
			} else {
				r = valueItem(n, h, o, periodMs)
				if o.TriggeredBy == "" && o.attribute() == ua.AttributeIDValue && triggers[it.GetAddress()] {
					// A point that triggers others starts once its links are made, so its first sample brings theirs.
					r.MonitoringMode = ua.MonitoringModeDisabled
				}
				handles[h] = monitored{itemID: it.GetItemId()}
			}
			reqs = append(reqs, r)
			ids = append(ids, it.GetItemId())
			points = append(points, it)
		}
		if len(reqs) == 0 {
			continue
		}
		res, err := sub.Monitor(sctx, ua.TimestampsToReturnBoth, reqs...)
		if err != nil {
			stopAll()
			return nil, err
		}
		for k, r := range res.Results {
			if k >= len(ids) {
				break
			}
			if r.StatusCode != ua.StatusOK {
				bad = append(bad, drv.Bad(ids[k], drv.QualityBad, time.Now().UnixMilli()))
				continue
			}
			if o := c.options(points[k]); o.Mode == modeValue {
				if t := strings.TrimSpace(o.TriggeredBy); t != "" {
					if triggered[t] == nil {
						triggered[t] = &links{}
					}
					triggered[t].items = append(triggered[t].items, r.MonitoredItemID)
					triggered[t].points = append(triggered[t].points, ids[k])
				} else if o.attribute() == ua.AttributeIDValue {
					created[points[k].GetAddress()] = r.MonitoredItemID
				}
			}
		}
	}
	for addr, l := range triggered {
		if err := c.link(sctx, sub, created, addr, l.items, periodMs); err != nil {
			if c.connLost(err) {
				stopAll()
				return nil, err
			}
			for _, p := range l.points {
				bad = append(bad, drv.Bad(p, drv.QualityBad, time.Now().UnixMilli()))
			}
		}
	}
	if len(bad) > 0 {
		report(bad)
	}
	go c.notifications(sctx, ch, handles, report)
	if refresh {
		c.addEventSub(sub)
		stops = append(stops, func() { c.dropEventSub(sub) })
		if err := sub.ConditionRefresh(sctx); err != nil && c.connLost(err) {
			stopAll()
			return nil, err
		}
	}
	return stopAll, nil
}

// links are the monitored items one node triggers, and their points.
type links struct{ items, points []uint32 }

// link makes the triggering links (SetTriggering): a point with triggeredBy is sampled, and reported when its triggering
// node changes. A triggering node that is not itself a point gets a monitored item of its own, sampled and never
// reported. The triggering item is created disabled and started only after the links are made: its first sample then
// brings the first samples of the points it triggers, which a sample taken before the links would leave waiting for
// the node's next change.
func (c *conn) link(ctx context.Context, sub *opcua.Subscription, created map[string]uint32, addr string, items []uint32, periodMs uint32) error {
	trig, point := created[addr]
	start := ua.MonitoringModeSampling
	if point {
		start = ua.MonitoringModeReporting
	} else {
		n, err := c.nodeID(ctx, addr)
		if err != nil {
			return fmt.Errorf("the triggering node %s: %w", addr, err)
		}
		r := valueItem(n, 0, &tagOptions{Mode: modeValue}, periodMs)
		r.MonitoringMode = ua.MonitoringModeDisabled
		res, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, r)
		if err != nil {
			return err
		}
		if len(res.Results) == 0 || res.Results[0].StatusCode != ua.StatusOK {
			return fmt.Errorf("the triggering node %s cannot be monitored", addr)
		}
		trig = res.Results[0].MonitoredItemID
	}
	linkErr := setLinks(ctx, sub, trig, addr, items)
	if linkErr != nil && !point {
		return linkErr
	}
	res, err := sub.SetMonitoringMode(ctx, start, trig)
	if err == nil && (len(res.Results) == 0 || res.Results[0] != ua.StatusOK) {
		err = fmt.Errorf("the triggering node %s cannot be started", addr)
	}
	return errors.Join(linkErr, err)
}

func setLinks(ctx context.Context, sub *opcua.Subscription, trig uint32, addr string, items []uint32) error {
	res, err := sub.SetTriggering(ctx, trig, items, nil)
	if err != nil {
		return err
	}
	for _, st := range res.AddResults {
		if st != ua.StatusOK {
			return fmt.Errorf("linking to the triggering node %s: %w", addr, st)
		}
	}
	return nil
}

func valueItem(n *ua.NodeID, h uint32, o *tagOptions, periodMs uint32) *ua.MonitoredItemCreateRequest {
	r := opcua.NewMonitoredItemCreateRequestWithDefaults(n, o.attribute(), h)
	if o.TriggeredBy != "" {
		r.MonitoringMode = ua.MonitoringModeSampling
	}
	r.ItemToMonitor.IndexRange = o.IndexRange
	r.RequestedParameters.SamplingInterval = float64(periodMs)
	if o.SamplingIntervalMs != nil {
		r.RequestedParameters.SamplingInterval = *o.SamplingIntervalMs
	}
	if o.QueueSize > 0 {
		r.RequestedParameters.QueueSize = o.QueueSize
	}
	if o.DiscardOldest != nil {
		r.RequestedParameters.DiscardOldest = *o.DiscardOldest
	}
	if f := o.filter(); f != nil {
		r.RequestedParameters.Filter = f
	}
	return r
}

func eventItem(n *ua.NodeID, h uint32, o *tagOptions) *ua.MonitoredItemCreateRequest {
	q := o.QueueSize
	if q == 0 {
		q = 1000 // a burst of events (a refresh) is kept, not folded into the last one
	}
	return &ua.MonitoredItemCreateRequest{
		ItemToMonitor:  &ua.ReadValueID{NodeID: n, AttributeID: ua.AttributeIDEventNotifier, DataEncoding: &ua.QualifiedName{}},
		MonitoringMode: ua.MonitoringModeReporting,
		RequestedParameters: &ua.MonitoringParameters{
			ClientHandle: h, DiscardOldest: true, QueueSize: q, Filter: ua.NewExtensionObject(eventFilter(o)),
		},
	}
}

func (c *conn) notifications(ctx context.Context, ch <-chan *opcua.PublishNotificationData, handles map[uint32]monitored, report func([]*pb.Value)) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-ch:
			if n == nil || n.Error != nil {
				continue
			}
			var vals []*pb.Value
			switch x := n.Value.(type) {
			case *ua.DataChangeNotification:
				for _, mi := range x.MonitoredItems {
					if m, ok := handles[mi.ClientHandle]; ok {
						vals = append(vals, toValue(m.itemID, mi.Value))
					}
				}
			case *ua.StatusChangeNotification:
				// the server ended the subscription (Bad_Timeout: no Publish reached it in time; Part 4 7.25.4): its
				// points are not followed until the client has made it again, whose first notification has them all
				if q := quality(x.Status); q != drv.QualityGood {
					now := time.Now().UnixMilli()
					for _, m := range handles {
						vals = append(vals, drv.Bad(m.itemID, q, now))
					}
				}
			case *ua.EventNotificationList:
				for _, ev := range x.Events {
					m, ok := handles[ev.ClientHandle]
					if !ok {
						continue
					}
					if v := eventValue(m.itemID, m.events, ev); v != nil {
						c.local.keep(m.key, v)
						vals = append(vals, v)
					}
				}
			}
			if len(vals) > 0 {
				report(vals)
			}
		}
	}
}

// eventSubs are the subscriptions with condition items, which a refresh command asks for the conditions again.
type eventSubs struct {
	mu   sync.Mutex
	subs map[*opcua.Subscription]bool
}

func (c *conn) addEventSub(s *opcua.Subscription) {
	c.events.mu.Lock()
	defer c.events.mu.Unlock()
	if c.events.subs == nil {
		c.events.subs = map[*opcua.Subscription]bool{}
	}
	c.events.subs[s] = true
}

func (c *conn) dropEventSub(s *opcua.Subscription) {
	c.events.mu.Lock()
	defer c.events.mu.Unlock()
	delete(c.events.subs, s)
}

// refreshConditions asks every subscription with condition items for the retained conditions again.
func (c *conn) refreshConditions(ctx context.Context) error {
	c.events.mu.Lock()
	subs := make([]*opcua.Subscription, 0, len(c.events.subs))
	for s := range c.events.subs {
		subs = append(subs, s)
	}
	c.events.mu.Unlock()
	if len(subs) == 0 {
		return refused("no condition point is subscribed to refresh")
	}
	for _, s := range subs {
		if err := s.ConditionRefresh(ctx); err != nil {
			return err
		}
	}
	return nil
}
