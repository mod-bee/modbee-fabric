// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// qualityOf: the DNP3 flags as the platform's quality. Not online, or its source lost: bad. Not updated since the
// device restarted: stale. Forced, over range, a reference error: a value, but not the measurement's own.
func qualityOf(f app.Flags, analog bool) uint32 {
	switch {
	case f&app.FlagOnline == 0 || f&app.FlagCommLost != 0:
		return drv.QualityBad
	case f&app.FlagRestart != 0:
		return drv.QualityStale
	case f&(app.FlagRemoteForced|app.FlagLocalForced) != 0:
		return drv.QualityLastKnown
	case analog && f&(app.FlagOverRange|app.FlagReferenceErr) != 0:
		return drv.QualityLastKnown
	}
	return drv.QualityGood
}

// store keeps a report and passes it to the subscriptions listening. An event's own time is its time.
func (c *conn) store(k string, v any, q uint32, at app.Timestamp) {
	r := report{value: v, quality: q, at: time.Now().UnixMilli()}
	if at != 0 {
		r.at = at.Time().UnixMilli()
	}
	c.mu.Lock()
	c.last[k] = r
	ls := make([]func(string, report), 0, len(c.listeners))
	for _, l := range c.listeners {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		l(k, r)
	}
}

// pointOf is the point a group's object is (static and event groups alike).
var pointOf = map[uint8]string{1: "bi", 2: "bi", 3: "dbi", 4: "dbi", 10: "bo", 11: "bo", 13: "bce", 20: "ctr", 22: "ctr", 21: "fc", 23: "fc",
	30: "ai", 32: "ai", 31: "fai", 33: "fai", 34: "db", 40: "ao", 42: "ao", 43: "ace", 50: "ti", 101: "bcd", 102: "ui", 110: "os", 111: "os",
	121: "ss", 122: "ss"}

// HandleMeasurements keeps the outstation's reports by point (client.Handler).
func (c *conn) HandleMeasurements(_ client.ResponseInfo, ms []client.Measurement) { c.keep(ms) }

// HandleFragment takes what is not point data from every response, unsolicited ones too (client.FragmentHandler):
// the internal indications, null responses' as well, and the virtual terminal's event data (g113).
func (c *conn) HandleFragment(info client.ResponseInfo, f *app.Fragment) {
	c.indications(info.IIN)
	c.terminal(f)
}

// indications: each IIN bit of a response as a point, internal-indication:0 (IIN1.0) to :15 (IIN2.7).
func (c *conn) indications(iin app.IIN) {
	for b := 0; b < 16; b++ {
		c.store(fmt.Sprintf("iin:%d", b), iin&(1<<b) != 0, drv.QualityGood, 0)
	}
}

func (c *conn) keep(ms []client.Measurement) {
	for _, m := range ms {
		short, ok := pointOf[m.GV.Group()]
		if !ok {
			continue
		}
		k := fmt.Sprintf("%s:%d", short, m.Index)
		switch v := m.Value.(type) {
		case app.Binary:
			c.store(k, v.Value, qualityOf(v.Flags, false), v.Time)
		case app.DoubleBitBinary:
			// Its code as the device told it, 0 moving and 3 both contacts at once among them: a number has them, a
			// bool has not (coerce). Whether the code can be trusted is for the flags to say.
			c.store(k, uint8(v.Value), qualityOf(v.Flags, false), v.Time)
		case app.Counter:
			c.store(k, v.Value, qualityOf(v.Flags, false), v.Time)
		case app.Analog:
			c.store(k, v.Value, qualityOf(v.Flags, true), v.Time)
		case app.AnalogDeadband:
			c.store(k, v.Value, drv.QualityGood, 0)
		case app.BinaryCommandEvent:
			c.store(k, v.Value, commandQuality(v.Status), v.Time)
		case app.AnalogCommandEvent:
			c.store(k, v.Value, commandQuality(v.Status), v.Time)
		case app.AbsoluteTime:
			c.store(k, v, drv.QualityGood, 0)
		case app.BCD:
			c.store(k, v, drv.QualityGood, 0)
		case app.UnsignedInteger:
			c.store(k, uint32(v.Value), drv.QualityGood, 0)
		case app.OctetString:
			c.store(k, append([]byte(nil), v.Data...), drv.QualityGood, 0)
		case app.SecurityStatistic:
			c.store(k, v.Value, qualityOf(v.Flags, false), v.Time)
		}
	}
}

// commandQuality: a command the outstation refused is reported, but it is not what the output does.
func commandQuality(s app.CommandStatus) uint32 {
	if s != app.StatusSuccess {
		return drv.QualityLastKnown
	}
	return drv.QualityGood
}

// settle keeps what a read of the gateway's own carried before the read returns, so that what follows reads it (the
// handler sees the same fragments later, on its own goroutine). For reads of current values: an event poll is left
// to the handler, which keeps each event once.
func (c *conn) settle(res *client.Result) {
	if res == nil {
		return
	}
	c.indications(res.IIN)
	c.keep(res.Measurements())
	for _, f := range res.Fragments {
		c.terminal(f)
	}
}

// terminal keeps the virtual terminal's event data (g113) of a fragment, by port.
func (c *conn) terminal(f *app.Fragment) {
	for _, h := range f.Headers {
		if h.GV.Group() != 113 {
			continue
		}
		for _, o := range h.Objects {
			if s, ok := o.Value.(app.OctetString); ok {
				c.store(fmt.Sprintf("vt:%d", o.Index), append([]byte(nil), s.Data...), drv.QualityGood, 0)
			}
		}
	}
}

// coerce: a reported value as the item's wire type reads it; nil when it has no such value (a double-bit input that is
// neither on nor off, read as a bool).
func coerce(x any, w pb.WireType) any {
	switch v := x.(type) {
	case uint8: // a double-bit's code: read as a number it stays its code
		if w == pb.WireType_BOOL {
			switch app.DoubleBit(v) {
			case app.DoubleBitOff:
				return false
			case app.DoubleBitOn:
				return true
			}
			return nil
		}
		return uint64(v)
	case uint32:
		switch w {
		case pb.WireType_INT32:
			return int64(int32(v))
		case pb.WireType_FLOAT64, pb.WireType_FLOAT32:
			return float64(v)
		}
		return uint64(v)
	case float64:
		switch w {
		case pb.WireType_INT32, pb.WireType_INT16:
			return int64(math.Round(v))
		}
		return v
	case app.BCD:
		switch w {
		case pb.WireType_INT64:
			if v.Negative {
				return -int64(v.Value)
			}
			return int64(v.Value)
		case pb.WireType_FLOAT64:
			if v.Negative {
				return -float64(v.Value)
			}
			return float64(v.Value)
		}
		return v.Value
	case app.AbsoluteTime:
		at := v.Time.Time().UTC().Format(time.RFC3339Nano)
		if w == pb.WireType_JSON {
			return map[string]any{"time": at, "interval": v.Interval, "units": strings.ToLower(fmt.Sprint(v.Units))}
		}
		return at
	case []byte:
		if w == pb.WireType_STRING {
			return string(v)
		}
		return v
	}
	return x
}

func value(it *pb.Item, r report) *pb.Value {
	x := coerce(r.value, it.GetWireType())
	if x == nil {
		return drv.Bad(it.GetItemId(), max(r.quality, drv.QualityBad), r.at)
	}
	v := drv.ToValue(it.GetItemId(), x, r.at)
	v.Quality = r.quality
	return v
}

// lost: the link failed under a request; the host redials.
func lost(err error) bool {
	return errors.Is(err, dnp3.ErrTimeout) || errors.Is(err, dnp3.ErrNotConnected) || errors.Is(err, dnp3.ErrConnectionLost) || errors.Is(err, dnp3.ErrClosed)
}

// Read reads the points once, through a plan made for them.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan: a scan's addresses parsed once.
type readPlan struct {
	c     *conn
	items []*pb.Item
	addrs []address
	errs  []error
}

func (c *conn) Plan(items []*pb.Item) drv.ReadPlan {
	r := &readPlan{c: c, items: items, addrs: make([]address, len(items)), errs: make([]error, len(items))}
	for i, it := range items {
		r.addrs[i], r.errs[i] = parse(it.GetAddress())
	}
	return r
}

func (r *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	c := r.c
	if c.m.State() != dnp3.StateConnected {
		return nil, errors.New("the outstation is not connected")
	}
	out := make([]*pb.Value, len(r.items))
	deadline := time.Now().Add(firstReport)
	for i, it := range r.items {
		if r.errs[i] != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
			continue
		}
		v, err := c.readOne(ctx, it, r.addrs[i], deadline)
		if err != nil && lost(err) {
			return nil, err
		}
		if v == nil {
			v = drv.Bad(it.GetItemId(), drv.QualityBad, time.Now().UnixMilli())
		}
		out[i] = v
	}
	return out, nil
}

// readOne: a point from its last report (asked for once when the outstation has not sent it yet), the rest from
// their own requests.
func (c *conn) readOne(ctx context.Context, it *pb.Item, a address, deadline time.Time) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	switch {
	case a.op != "":
		c.mu.Lock()
		r, ok := c.last[a.key()]
		c.mu.Unlock()
		if !ok {
			r = report{value: zeroOf(it.GetWireType()), quality: drv.QualityGood, at: now}
		}
		return value(it, r), nil
	case a.long == "attribute":
		return c.readAttribute(ctx, it, a)
	case a.path != "":
		return c.readFile(ctx, it, a)
	case a.long == "master-statistic":
		stats := c.m.SecurityStatistics()
		if int(a.index) >= len(stats) {
			return nil, nil
		}
		return value(it, report{value: stats[a.index], quality: drv.QualityGood, at: now}), nil
	}
	k := a.key()
	kd := kinds[a.long]
	if kd.polled {
		res, err := c.m.Read(ctx, pointRead(a, kd))
		if err != nil {
			return nil, err
		}
		c.settle(res)
	}
	asked := kd.polled
	for {
		c.mu.Lock()
		r, ok := c.last[k]
		c.mu.Unlock()
		if ok {
			return value(it, r), nil
		}
		if !asked {
			asked = true
			if err := c.ask(ctx, a, kd); err != nil {
				return nil, err
			}
			continue
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, nil // never reported: no such point?
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pointRead is the request for one point's static object: time and interval is group 50 variation 4 (a read of the
// group's variation 0 is not defined); every other type is its static group in any variation.
func pointRead(a address, kd kind) app.Header {
	if a.long == "time-interval" {
		return app.IndexRange(app.G50V4, a.index, a.index)
	}
	return app.IndexRange(app.GV(kd.group, 0), a.index, a.index)
}

// ask reads a point the outstation has not reported: its static object, or the events of an event-only type.
func (c *conn) ask(ctx context.Context, a address, kd kind) error {
	var h app.Header
	switch {
	case kd.group != 0:
		h = pointRead(a, kd)
	case a.long == "virtual-terminal":
		h = app.AllObjects(app.GV(113, 0))
	case a.long == "binary-command-event":
		h = app.AllObjects(app.G13V0)
	case a.long == "analog-command-event":
		h = app.AllObjects(app.G43V0)
	default:
		return nil
	}
	res, err := c.m.Read(ctx, h)
	if err != nil && lost(err) {
		return err
	}
	c.settle(res)
	return nil
}

// zeroOf: an operation's value before it first ran.
func zeroOf(w pb.WireType) any {
	switch w {
	case pb.WireType_BOOL:
		return false
	case pb.WireType_STRING, pb.WireType_DATETIME:
		return ""
	case pb.WireType_JSON:
		return map[string]any{}
	}
	return uint32(0)
}
