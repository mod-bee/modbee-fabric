// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/service"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type conn struct {
	cl     *client.Client
	cfg    Config
	target client.Target
	// single: the device refused ReadPropertyMultiple, so it is read one property at a time.
	single atomic.Bool
	// singleWrite: the device refused WritePropertyMultiple, so it is written one property at a time.
	singleWrite atomic.Bool
	// noCOVMultiple: the device does not take SubscribeCOVPropertyMultiple, so it is subscribed object by object.
	noCOVMultiple atomic.Bool
	// kinds: each point's datatype as the device last answered it, which a write is encoded as.
	kinds sync.Map // point.key() → gobacnet.ValueKind

	mu sync.Mutex
	// sent: what the gateway last sent to a command point (@reinitialize …), which it reads back.
	sent map[string]any
	// events: the newest event (or audit) notification for each @events / @audit point.
	events    map[string]any
	listeners map[*listener]struct{}
	// asking: the devices that sent a Who-Am-I, by vendor, model and serial number.
	asking map[string]asker
	// registered: the notification classes the gateway added itself to, removed again on Close.
	registered []registration

	// runs: the subscriptions' COV runs, told when the device restarts.
	runs map[*covRun]struct{}
	// stopRestarts ends the program's restart listeners for this connection; releasePort gives back the BACnet port
	// it sends from ("standard").
	stopRestarts, releasePort func()

	audits client.AuditStream
	failed chan error
	once   sync.Once
	done   chan struct{}
	closed sync.Once
}

// Failed yields once when the connection has failed under a subscription (a renewal or a poll found no device).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) fail(err error) {
	c.once.Do(func() { c.failed <- err })
}

func (c *conn) Close() error {
	var err error
	c.closed.Do(func() {
		close(c.done)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c.unregister(ctx)
		cancel()
		if c.audits != nil {
			c.audits.Close()
		}
		if c.stopRestarts != nil {
			c.stopRestarts()
		}
		err = c.cl.Close()
		if c.releasePort != nil {
			c.releasePort()
		}
	})
	return err
}

// refused: the device answered, refusing (an Error, Reject or Abort PDU, or a BVLC NAK) — the point is bad, the link
// is up.
func refused(err error) bool {
	var e *gobacnet.ErrorResponse
	var r *gobacnet.RejectError
	var a *gobacnet.AbortError
	var b *client.BVLCOperationError
	return errors.As(err, &e) || errors.As(err, &r) || errors.As(err, &a) || errors.As(err, &b)
}

// refusal is a refused write in words: the device's error code and class as BACnet names them ("unknown object"),
// not the PDU's numbers.
func refusal(err error) string {
	var e *gobacnet.ErrorResponse
	if errors.As(err, &e) {
		return fmt.Sprintf("the device refused the write: %s (%s)", strings.ReplaceAll(gobacnet.ErrorCodeName(e.Code), "-", " "), gobacnet.ErrorClassName(e.Class))
	}
	return err.Error()
}

// Identity: the device object's name, vendor and model (the device instance set on the connection) — Dial asks it
// too, so a link is up only while the device answers.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if c.cfg.DeviceInstance == nil {
		return drv.Identified(ctx, drv.Say("BACnet/IP at {host}:{port}", "host", c.cfg.Host, "port", c.cfg.Port)), nil
	}
	name, err := c.deviceName(ctx)
	if err != nil {
		return "", err
	}
	dev := c.device()
	props := []gobacnet.PropertyIdentifier{gobacnet.PropertyVendorName, gobacnet.PropertyModelName, gobacnet.PropertyFirmwareRevision}
	pts := make([]point, len(props))
	for i, pr := range props {
		pts[i] = point{object: dev, prop: gobacnet.PropertyReference{Identifier: pr}}
	}
	if res, err := c.batch(ctx, pts); err == nil {
		var about []string
		for _, r := range res {
			if s, ok := text(r.v); r.err == nil && ok && s != "" {
				about = append(about, s)
			}
		}
		if len(about) > 0 {
			return drv.Identified(ctx, drv.Say("BACnet device {instance}, {name} ({about})", "instance", *c.cfg.DeviceInstance,
				"name", strconv.Quote(name), "about", joinWords(about))), nil
		}
	}
	return drv.Identified(ctx, drv.Say("BACnet device {instance}, {name}", "instance", *c.cfg.DeviceInstance, "name", strconv.Quote(name))), nil
}

func joinWords(w []string) string {
	out := w[0]
	for _, s := range w[1:] {
		out += ", " + s
	}
	return out
}

func (c *conn) device() gobacnet.ObjectIdentifier {
	inst := uint32(gobacnet.MaxObjectInstance) // the wildcard instance: whichever device answers
	if c.cfg.DeviceInstance != nil {
		inst = uint32(*c.cfg.DeviceInstance)
	}
	return gobacnet.ObjectIdentifier{Type: gobacnet.ObjectTypeDevice, Instance: inst}
}

// deviceName is the device object's name; an error says whether the device refused or did not answer.
func (c *conn) deviceName(ctx context.Context) (string, error) {
	v, err := c.cl.ReadProperty(ctx, c.target, c.device(), gobacnet.PropertyReference{Identifier: gobacnet.PropertyObjectName})
	if err != nil {
		if refused(err) {
			return "", fmt.Errorf("no device %d answers at %s: %v", *c.cfg.DeviceInstance, c.cfg.Host, err)
		}
		return "", fmt.Errorf("no answer from %s:%d within the timeout: %w", c.cfg.Host, c.cfg.Port, err)
	}
	name, _ := text(v)
	return name, nil
}

// result is one property's answer: its value, or the device's refusal of it.
type result struct {
	v   gobacnet.ApplicationValue
	err error
}

// Read reads the points once, through a plan made for them.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan: a scan's points parsed once; the plain properties apart from the logs and service points.
type readPlan struct {
	c          *conn
	items      []*pb.Item
	bad        []int
	special    []int
	specialPts []point
	at         []int
	pts        []point
}

func (c *conn) Plan(items []*pb.Item) drv.ReadPlan {
	r := &readPlan{c: c, items: items}
	for i, it := range items {
		p, err := parse(it)
		switch {
		case err != nil:
			r.bad = append(r.bad, i)
		case !p.plain():
			r.special, r.specialPts = append(r.special, i), append(r.specialPts, p)
		default:
			r.at, r.pts = append(r.at, i), append(r.pts, p)
		}
	}
	return r
}

// Read reads every point and returns them together.
func (r *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	return r.ReadParts(ctx, nil)
}

// ReadParts reads properties up to perRequest to a request (one ReadPropertyMultiple), each request's values handed to
// `part` as it answers; a log's records and the service points are read each on its own. A batch the device refuses
// whole is read again one property at a time; when that works, the device does not take ReadPropertyMultiple, and is
// read that way from then on.
func (r *readPlan) ReadParts(ctx context.Context, part func([]*pb.Value)) ([]*pb.Value, error) {
	c, items, pts, at := r.c, r.items, r.pts, r.at
	out := make([]*pb.Value, len(items))
	for _, i := range r.bad {
		out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, time.Now().UnixMilli())
	}
	for k, i := range r.special {
		v, err := c.readSpecial(ctx, r.specialPts[k], items[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	if part != nil && len(r.bad)+len(r.special) > 0 {
		got := make([]*pb.Value, 0, len(r.bad)+len(r.special))
		for _, i := range append(append([]int{}, r.bad...), r.special...) {
			got = append(got, out[i])
		}
		part(got)
	}
	for start := 0; start < len(pts); start += perRequest {
		end := min(start+perRequest, len(pts))
		res, err := c.batch(ctx, pts[start:end])
		if err != nil {
			return nil, err
		}
		now := time.Now().UnixMilli()
		for k, i := range at[start:end] {
			out[i] = c.valueOf(items[i], pts[start+k], res[k], now)
		}
		if part != nil {
			got := make([]*pb.Value, 0, end-start)
			for _, i := range at[start:end] {
				got = append(got, out[i])
			}
			part(got)
		}
	}
	return out, nil
}

// valueOf is one property's answer as the item's value, its datatype kept for writes.
func (c *conn) valueOf(it *pb.Item, p point, r result, now int64) *pb.Value {
	if r.err != nil {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now)
	}
	if r.v.Kind != gobacnet.ValueNull {
		c.kinds.Store(p.key(), r.v.Kind)
	}
	v, ok := valueOf(p, r.v, it.GetWireType())
	if !ok {
		return drv.Bad(it.GetItemId(), drv.QualityBad, now)
	}
	return drv.ToValue(it.GetItemId(), v, now)
}

// batch reads points in one request, or one at a time when the device does not take ReadPropertyMultiple. An error is
// the link's (no answer); a point the device refuses has its own.
func (c *conn) batch(ctx context.Context, pts []point) ([]result, error) {
	if len(pts) > 1 && !c.single.Load() {
		specs := make([]service.ReadAccessSpecification, len(pts))
		for i, p := range pts {
			specs[i] = service.ReadAccessSpecification{Object: p.object, Properties: []gobacnet.PropertyReference{p.prop}}
		}
		got, err := c.cl.ReadPropertyMultipleBatched(ctx, c.target, specs, client.RPMBatchOptions{MaxPropertiesPerBatch: perRequest})
		if err != nil && !refused(err) {
			return nil, err
		}
		if err == nil {
			if res, ok := matched(pts, got); ok && !allFailed(res) {
				return res, nil
			}
		}
	}
	res := make([]result, len(pts))
	for k, p := range pts {
		v, err := c.cl.ReadProperty(ctx, c.target, p.object, p.prop)
		if err != nil && !refused(err) {
			return nil, err
		}
		res[k] = result{v, err}
	}
	if len(pts) > 1 && !allFailed(res) {
		c.single.Store(true) // refused together, answered alone: no ReadPropertyMultiple
	}
	return res, nil
}

// matched puts a ReadPropertyMultiple's answers in the order of the points asked for; false when one is missing.
func matched(pts []point, got []service.ReadAccessResult) ([]result, bool) {
	answers := map[string]result{}
	for _, r := range got {
		for _, pr := range r.Properties {
			answers[point{object: r.Object, prop: pr.Property}.key()] = result{pr.Value, pr.Err}
		}
	}
	res := make([]result, len(pts))
	for i, p := range pts {
		r, ok := answers[p.key()]
		if !ok {
			return nil, false
		}
		res[i] = r
	}
	return res, true
}

func allFailed(res []result) bool {
	for _, r := range res {
		if r.err == nil {
			return false
		}
	}
	return true
}

func (c *conn) priority() uint8 {
	if c.cfg.WritePriority != nil && *c.cfg.WritePriority >= 1 && *c.cfg.WritePriority <= 16 {
		return uint8(*c.cfg.WritePriority)
	}
	return 8
}

// kindOf is the point's datatype: as last read, else read now (a write is encoded as what the property holds). A
// schedule's weekly and exception schedules hold the datatype of its schedule-default.
func (c *conn) kindOf(ctx context.Context, p point) (gobacnet.ValueKind, bool, error) {
	if k, ok := c.kinds.Load(p.key()); ok && !scheduled(p) {
		return k.(gobacnet.ValueKind), true, nil
	}
	if scheduled(p) {
		p = point{object: p.object, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyScheduleDefault}}
	}
	v, err := c.cl.ReadProperty(ctx, c.target, p.object, p.prop)
	if err != nil {
		if refused(err) {
			return 0, false, nil // the device may still take the write
		}
		return 0, false, err
	}
	if v.Kind == gobacnet.ValueNull {
		return 0, false, nil // a relinquished slot says nothing of the type
	}
	c.kinds.Store(p.key(), v.Kind)
	return v.Kind, true, nil
}

// scheduled: a schedule's lists of time values, whose values are the schedule's own datatype.
func scheduled(p point) bool {
	return p.object.Type == gobacnet.ObjectTypeSchedule &&
		(p.prop.Identifier == gobacnet.PropertyWeeklySchedule || p.prop.Identifier == gobacnet.PropertyExceptionSchedule)
}

// write is one property write, ready to send: where its status goes, and its priority.
type write struct {
	status *pb.WriteStatus
	p      point
	val    gobacnet.ApplicationValue
	prio   *uint8
}

// Write writes properties together (WritePropertyMultiple, falling back to one at a time), the service points and
// list edits each on its own.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	var batch []write
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		p, err := parse(it)
		if err != nil {
			st.Error = err.Error()
			continue
		}
		v, err := drv.FromValue(w.GetValue())
		if err != nil {
			st.Error = err.Error()
			continue
		}
		if !p.plain() || listEdit(it) != "" {
			if err := c.writeSpecial(ctx, p, it, v); err != nil {
				if !refused(err) && !isUsage(err) {
					return nil, err
				}
				st.Error = refusal(err)
				continue
			}
			st.Ok = true
			continue
		}
		wr, err := c.prepare(ctx, p, it, v)
		if err != nil {
			if !refused(err) && !isUsage(err) {
				return nil, err
			}
			st.Error = refusal(err)
			continue
		}
		wr.status = st
		batch = append(batch, wr)
	}
	return out, c.send(ctx, batch)
}

// usage is a write the gateway refuses before sending anything: the value does not fit the point.
type usage struct{ error }

func isUsage(err error) bool {
	var u usage
	return errors.As(err, &u)
}

// prepare encodes a property write: at the connection's priority for a commandable object's present value, null
// relinquishing that slot.
func (c *conn) prepare(ctx context.Context, p point, it *pb.Item, v any) (write, error) {
	var prio *uint8
	if p.isPresentValue() && commandable(p.object.Type) {
		pr := c.priority()
		prio = &pr
	}
	switch {
	case v == nil && prio != nil:
		return write{p: p, val: gobacnet.NullValue(), prio: prio}, nil
	case v == nil && it.GetWireType() != pb.WireType_JSON:
		return write{}, usage{errors.New("null relinquishes a commandable object's present value; this property has no priority array")}
	}
	kind, known, err := c.kindOf(ctx, p)
	if err != nil {
		return write{}, err
	}
	val, err := encode(p, it.GetWireType(), kind, known, v)
	if err != nil {
		return write{}, usage{err}
	}
	return write{p: p, val: val, prio: prio}, nil
}

// writesPerRequest: property writes to one WritePropertyMultiple.
const writesPerRequest = 16

// send sends prepared writes: together when there are several and the device takes WritePropertyMultiple (16 to a
// request), else one at a time. The writes of a request the device refuses, and those after it, are sent again
// alone, so each has its own answer; a device that refuses the service itself is written one property at a time from
// then on.
func (c *conn) send(ctx context.Context, ws []write) error {
	if len(ws) > 1 && !c.singleWrite.Load() {
		specs := make([]service.WriteAccessSpecification, len(ws))
		for i, w := range ws {
			specs[i] = service.WriteAccessSpecification{Object: w.p.object, Properties: []service.WritePropertyValue{{Property: w.p.prop, Value: w.val, Priority: w.prio}}}
		}
		res, err := c.cl.WritePropertyMultipleBatched(ctx, c.target, specs, client.WPMBatchOptions{MaxSpecsPerBatch: writesPerRequest})
		done := 0
		for _, b := range res.Batches {
			if b.State == client.BatchWriteCompleted {
				for _, w := range ws[done : done+len(b.Writes)] {
					w.status.Ok = true
				}
				done += len(b.Writes)
			}
		}
		if err == nil {
			return nil
		}
		if !refused(err) {
			return err
		}
		if notTaken(err) {
			c.singleWrite.Store(true)
		}
		ws = ws[done:]
	}
	for _, w := range ws {
		if err := c.cl.WriteProperty(ctx, c.target, w.p.object, w.p.prop, w.val, w.prio); err != nil {
			if !refused(err) {
				return err
			}
			w.status.Error = refusal(err)
			continue
		}
		w.status.Ok = true
	}
	return nil
}

// notTaken: a refusal of the request itself (a Reject, an Abort, a services-class Error), not of one of its writes.
func notTaken(err error) bool {
	var e *gobacnet.ErrorResponse
	if errors.As(err, &e) {
		return e.Class == errorClassServices
	}
	return true
}

const errorClassServices = 5
