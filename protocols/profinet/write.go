// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-profinet/controller"
	"github.com/otfabric/go-profinet/pnio"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		id := w.GetItem().GetItemId()
		if err := c.write(ctx, w); err != nil {
			out[i] = &pb.WriteStatus{ItemId: id, Error: err.Error()}
			continue
		}
		out[i] = &pb.WriteStatus{ItemId: id, Ok: true}
	}
	return out, nil
}

func (c *conn) write(ctx context.Context, w *pb.WriteItem) error {
	it := w.GetItem()
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	if !a.writable() {
		return fmt.Errorf("%s is read only", a.key())
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return err
	}
	if a.kind == kindStation {
		return c.writeStation(ctx, a, v)
	}
	if !c.running() {
		return fmt.Errorf("device %s is not exchanging data", c.cfg.StationName)
	}
	switch a.kind {
	case kindOut:
		return c.writeOutput(it, a, v)
	case kindRecord:
		b, err := encode(it, v, 0, "")
		if err != nil {
			return err
		}
		return c.writeRecord(ctx, a.at, a.index, b)
	}
	at := c.layout.dap()
	if a.hasAt {
		at = a.at
	}
	data, err := c.readRecord(ctx, at, imIndex(a.im))
	if err != nil {
		return fmt.Errorf("reading I&M%d before the write: %w", a.im, err)
	}
	b, err := imWith(a.im, data, a.field, v)
	if err != nil {
		return err
	}
	return c.writeRecord(ctx, at, imIndex(a.im), b)
}

func (c *conn) writeRecord(ctx context.Context, at slotSub, index uint16, data []byte) error {
	wctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	api := uint32(0)
	if s, ok := c.layout.subs[at]; ok {
		api = s.api
	}
	return c.dev.WriteRecord(wctx, controller.Record{API: api, Slot: at.slot, Subslot: at.subslot, Index: pnio.Index(index)}, data)
}

// writeOutput changes a data item (or bytes, or the whole data) of what the gateway sends an output submodule; the
// next cycle carries it.
func (c *conn) writeOutput(it *pb.Item, a address, v any) error {
	s, err := c.layout.sub(a.at)
	if err != nil {
		return err
	}
	if s.outLen == 0 {
		return fmt.Errorf("%s has no output data", a.at)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	buf := append([]byte(nil), c.outputs[a.at]...)
	if len(buf) != s.outLen {
		buf = make([]byte, s.outLen)
	}
	off, n, dataType := 0, s.outLen, ""
	switch {
	case a.item >= 0:
		if a.item >= len(s.out) {
			return fmt.Errorf("%s has %d output data items", a.at, len(s.out))
		}
		d := s.out[a.item]
		off, n, dataType = d.offset, d.size, d.dataType
	case a.byte >= 0:
		off = a.byte
		n = drv.Size(it.GetWireType())
		if n == 0 {
			n = s.outLen - off
		}
	}
	if off+n > len(buf) {
		return fmt.Errorf("%s: %d bytes from byte %d lie past its %d bytes", a.at, n, off, len(buf))
	}
	if bit := int(it.GetBitIndex()); it.GetWireType() == pb.WireType_BOOL && bit >= 0 {
		on, err := drv.Truthy(v)
		if err != nil {
			return err
		}
		i, mask, err := bitOf(buf[off:off+n], bit)
		if err != nil {
			return err
		}
		if on {
			buf[off+i] |= mask
		} else {
			buf[off+i] &^= mask
		}
		return c.send(a.at, buf)
	}
	b, err := encode(it, v, n, dataType)
	if err != nil {
		return err
	}
	if len(b) < n && a.item >= 0 {
		// A number narrower than its data item is written right-aligned (big-endian).
		b = append(make([]byte, n-len(b)), b...)
	}
	copy(buf[off:], b)
	return c.send(a.at, buf)
}

// send hands a submodule's output data to the controller (the next cycle carries it); c.mu is held.
func (c *conn) send(at slotSub, buf []byte) error {
	if err := c.dev.SetOutput(at.slot, at.subslot, buf, pnio.IOxSGood); err != nil {
		return err
	}
	c.outputs[at] = buf
	c.changed()
	return nil
}

// writeStation is DCP: a new station name or IP address for the device (stored by it when the connection's
// settings say permanent), or its signal (flashing its LED).
func (c *conn) writeStation(ctx context.Context, a address, v any) error {
	cl := c.node.ctrl.DCP()
	mac := c.dev.MAC()
	wctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	switch a.field {
	case "signal":
		on, err := drv.Truthy(v)
		if err != nil {
			return err
		}
		if !on {
			return nil
		}
		return cl.Signal(wctx, mac)
	case "name":
		return cl.SetName(wctx, mac, fmt.Sprint(v), c.cfg.Permanent)
	case "ip":
		s, err := parseSuite(fmt.Sprint(v))
		if err != nil {
			return err
		}
		return cl.SetIP(wctx, mac, s, c.cfg.Permanent)
	}
	return errors.New("the MAC address is read only")
}

// Subscribe reports the points as they change (drv.Subscriber): the cyclic IO data with the cycle that changes it
// (cyclic.go), each alarm as it comes; the diagnosis, the state and the module difference at once and again at each
// alarm and change of state (a device announces each change of its diagnosis, or of a module, with an alarm); the rest
// (records, I&M, statistics, DCP), which nothing announces, every period.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) (func(), error) {
	var alarmItems, cyclicItems, toldItems, polled []*pb.Item
	for _, it := range items {
		a, err := parse(it.GetAddress())
		switch {
		case err == nil && a.kind == kindAlarms:
			alarmItems = append(alarmItems, it)
		case err == nil && a.cyclic():
			cyclicItems = append(cyclicItems, it)
		case err == nil && (a.kind == kindDiagnosis || a.kind == kindState || a.kind == kindModuleDiff):
			toldItems = append(toldItems, it)
		default:
			polled = append(polled, it)
		}
	}
	sctx, cancel := context.WithCancel(ctx)
	if len(cyclicItems) > 0 {
		go c.follow(sctx, cyclicItems, report)
	}
	if len(alarmItems) > 0 {
		c.mu.Lock()
		key := c.nextSub
		c.nextSub++
		c.alarmSubs[key] = func(e map[string]any) {
			var vals []*pb.Value
			for _, it := range alarmItems {
				a, _ := parse(it.GetAddress())
				if a.hasAt && (a.at.slot != uint16(toU(e["slot"])) || a.at.subslot != uint16(toU(e["subslot"]))) {
					continue
				}
				vals = append(vals, drv.ToValue(it.GetItemId(), e, nowMs()))
			}
			if len(vals) > 0 {
				report(vals)
			}
		}
		c.mu.Unlock()
		go func() {
			<-sctx.Done()
			c.mu.Lock()
			delete(c.alarmSubs, key)
			c.mu.Unlock()
		}()
		report(c.readAll(sctx, alarmItems))
	}
	if len(toldItems) > 0 {
		go func() {
			last := map[uint32]*pb.Value{}
			for {
				c.mu.Lock()
				told := c.told
				c.mu.Unlock()
				var changed []*pb.Value
				for _, v := range c.readAll(sctx, toldItems) {
					if !drv.SameValue(last[v.GetItemId()], v) {
						last[v.GetItemId()] = v
						changed = append(changed, v)
					}
				}
				if len(changed) > 0 {
					report(changed)
				}
				select {
				case <-sctx.Done():
					return
				case <-told:
				}
			}
		}()
	}
	if len(polled) > 0 {
		period := time.Duration(max(periodMs, 10)) * time.Millisecond
		go func() {
			last := map[uint32]*pb.Value{}
			tick := time.NewTicker(period)
			defer tick.Stop()
			for {
				var changed []*pb.Value
				for _, v := range c.readAll(sctx, polled) {
					if !drv.SameValue(last[v.GetItemId()], v) {
						last[v.GetItemId()] = v
						changed = append(changed, v)
					}
				}
				if len(changed) > 0 {
					report(changed)
				}
				select {
				case <-sctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	return cancel, nil
}

func (c *conn) readAll(ctx context.Context, items []*pb.Item) []*pb.Value {
	v, _ := c.Read(ctx, items)
	return v
}

func toU(v any) uint64 {
	switch x := v.(type) {
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint64:
		return x
	case int:
		return uint64(x)
	}
	return 0
}
