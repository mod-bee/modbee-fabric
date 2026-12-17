// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// tagOptions are a point's own write settings (Item.optionsJson; FIELD_PROTOCOLS 'dnp3' tagOptions).
type tagOptions struct {
	// Operation: how a binary output is commanded: "latch" (the default), "pulse" or "trip-close".
	Operation string `json:"operation"`
	OnTimeMs  *int   `json:"onTimeMs"`
	OffTimeMs *int   `json:"offTimeMs"`
	Count     *int   `json:"count"`
	// Mode overrides the connection's control mode: "select-operate", "direct" or "direct-no-ack".
	Mode string `json:"mode"`
	// Broadcast sends an operation to every outstation on the line: "no-confirm", "confirm" or "optional-confirm".
	Broadcast string `json:"broadcast"`
	// Append adds a written file's content to its end.
	Append bool `json:"append"`
}

var modes = map[string]client.CommandMode{"select-operate": client.SelectBeforeOperate, "direct": client.DirectOperate,
	"direct-no-ack": client.DirectOperateNoAck}

var broadcasts = map[string]uint16{"no-confirm": 0xFFFD, "confirm": 0xFFFE, "optional-confirm": 0xFFFF}

// controlOf reads a point's options, or says what is wrong with them.
func controlOf(it *pb.Item) (tagOptions, error) {
	var o tagOptions
	if raw := strings.TrimSpace(it.GetOptionsJson()); raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			return o, fmt.Errorf("the point's options: %w", err)
		}
	}
	switch o.Operation {
	case "", "latch", "pulse", "trip-close":
	default:
		return o, fmt.Errorf("operation %q is not latch, pulse or trip-close", o.Operation)
	}
	if _, ok := modes[o.Mode]; !ok && o.Mode != "" && o.Mode != "connection" {
		return o, fmt.Errorf("control mode %q is not select-operate, direct or direct-no-ack", o.Mode)
	}
	if _, ok := broadcasts[o.Broadcast]; !ok && o.Broadcast != "" && o.Broadcast != "no" {
		return o, fmt.Errorf("broadcast %q is not no-confirm, confirm or optional-confirm", o.Broadcast)
	}
	if o.Count != nil && (*o.Count < 1 || *o.Count > 255) {
		return o, errors.New("a pulse count is 1 to 255")
	}
	return o, nil
}

// outputCmd is one output's command of a write batch.
type outputCmd struct {
	st   *pb.WriteStatus
	a    address
	cmd  client.Command
	want any
}

// Write sends the batch's controls of one mode in one request (as many as the outstation takes at once), the rest
// one by one, in order.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	controls := map[client.CommandMode][]outputCmd{}
	var order []client.CommandMode
	for i, w := range items {
		it := w.GetItem()
		st := &pb.WriteStatus{ItemId: it.GetItemId()}
		out[i] = st
		if ct, mode, ok, err := c.commandOf(it, w.GetValue(), st); ok || err != nil {
			if err != nil {
				st.Error = err.Error()
				continue
			}
			if _, seen := controls[mode]; !seen {
				order = append(order, mode)
			}
			controls[mode] = append(controls[mode], ct)
			continue
		}
		err := c.writeOne(ctx, it, w.GetValue())
		if err != nil && lost(err) {
			return nil, err // the link: the host redials
		}
		if err != nil {
			st.Error = err.Error()
			continue
		}
		st.Ok = true
	}
	for _, mode := range order {
		if err := c.operateAll(ctx, mode, controls[mode]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// commandOf: a write of an output as its control and mode (ok), or not an output's write.
func (c *conn) commandOf(it *pb.Item, pv *pb.Value, st *pb.WriteStatus) (outputCmd, client.CommandMode, bool, error) {
	a, err := parse(it.GetAddress())
	if err != nil || a.op != "" || a.path != "" || a.long == "attribute" || kinds[a.long].write != control {
		return outputCmd{}, 0, false, nil
	}
	o, err := controlOf(it)
	if err != nil {
		return outputCmd{}, 0, false, err
	}
	v, err := drv.FromValue(pv)
	if err != nil {
		return outputCmd{}, 0, false, err
	}
	cmd, want, err := command(a.long, a.index, it.GetWireType(), v, o)
	if err != nil {
		return outputCmd{}, 0, false, err
	}
	mode, ok := modes[o.Mode]
	if !ok {
		mode = modes[c.cfg.Control] // "" is select-operate
	}
	return outputCmd{st: st, a: a, cmd: cmd, want: want}, mode, true, nil
}

// operateAll commands outputs in one request; those the outstation could not take in one (too many objects) are
// sent again one by one. A latch or a set-point waits until the outstation reports the new status.
func (c *conn) operateAll(ctx context.Context, mode client.CommandMode, cs []outputCmd) error {
	cmds := make([]client.Command, len(cs))
	for i, ct := range cs {
		cmds[i] = ct.cmd
	}
	statuses, err := c.m.Operate(ctx, mode, cmds...)
	if err != nil && lost(err) {
		return err
	}
	for i, ct := range cs {
		switch {
		case i < len(statuses) && statuses[i] == app.StatusSuccess:
			ct.st.Ok = true
		case len(cs) > 1 && (i >= len(statuses) || statuses[i] == app.StatusTooManyObjects):
			if err := c.operateAll(ctx, mode, cs[i:i+1]); err != nil {
				return err
			}
			continue
		case i < len(statuses):
			ct.st.Error = fmt.Sprintf("the outstation refused it: %v", statuses[i])
		default:
			ct.st.Error = fmt.Sprintf("the outstation refused it: %v", err)
		}
		if ct.st.Ok && ct.want != nil {
			c.confirm(ctx, kinds[ct.a.long].group, ct.a.index, ct.a.key(), ct.want)
		}
	}
	return nil
}

func (c *conn) writeOne(ctx context.Context, it *pb.Item, pv *pb.Value) error {
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	o, err := controlOf(it)
	if err != nil {
		return err
	}
	v, err := drv.FromValue(pv)
	if err != nil {
		return err
	}
	switch {
	case a.op != "":
		outcome, err := c.run(ctx, a, v, o, it.GetWireType())
		if err != nil {
			return err
		}
		c.store(a.key(), outcome, drv.QualityGood, 0)
		return nil
	case a.long == "attribute":
		return c.writeAttribute(ctx, it, a, v)
	case a.path != "":
		return c.writeFile(ctx, it, a, v, o)
	}
	switch kinds[a.long].write {
	case written:
		return c.writeObject(ctx, it, a, v)
	}
	return fmt.Errorf("a DNP3 %s is read only: write its output point", a.long)
}

func number(v any) (float64, error) {
	switch x := v.(type) {
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case uint32:
		return float64(x), nil
	case uint8:
		return float64(x), nil
	case float64:
		return x, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

// command: the control that writes v to an output point, and the status it leaves (nil: a pulse leaves none).
func command(long string, index uint32, w pb.WireType, v any, o tagOptions) (client.Command, any, error) {
	if long == "binary-output" {
		on, err := drv.Truthy(v)
		if err != nil {
			return client.Command{}, nil, err
		}
		crob := app.CROB{Op: app.OpLatchOff, Count: 1, OnTime: uint32(intOr(o.OnTimeMs, 1000)), OffTime: uint32(intOr(o.OffTimeMs, 1000))}
		if o.Count != nil {
			crob.Count = uint8(*o.Count)
		}
		var want any
		switch o.Operation {
		case "pulse":
			crob.Op = app.OpPulseOff
			if on {
				crob.Op = app.OpPulseOn
			}
		case "trip-close":
			crob.Op, crob.TripClose = app.OpPulseOn, app.TCCTrip
			if on {
				crob.TripClose = app.TCCClose
			}
		default:
			crob.OnTime, crob.OffTime = 0, 0
			if on {
				crob.Op = app.OpLatchOn
			}
			want = on
		}
		return client.Command{Index: index, Value: crob}, want, nil
	}
	f, err := number(v)
	if err != nil {
		return client.Command{}, nil, err
	}
	setpoint := func(gv app.GroupVariation, x float64) client.Command {
		return client.Command{Index: index, Value: app.AnalogOutput{Value: x}, GV: gv}
	}
	switch w {
	case pb.WireType_INT16:
		if f < math.MinInt16 || f > math.MaxInt16 {
			return client.Command{}, nil, fmt.Errorf("%v does not fit an int16 setpoint", v)
		}
		return setpoint(app.G41V2, math.Round(f)), math.Round(f), nil
	case pb.WireType_INT32:
		if f < math.MinInt32 || f > math.MaxInt32 {
			return client.Command{}, nil, fmt.Errorf("%v does not fit an int32 setpoint", v)
		}
		return setpoint(app.G41V1, math.Round(f)), math.Round(f), nil
	case pb.WireType_FLOAT32:
		return setpoint(app.G41V3, float64(float32(f))), float64(float32(f)), nil
	}
	return setpoint(app.G41V4, f), f, nil
}

// confirm: reads the output's status back until the outstation reports what was commanded (or a few seconds pass) —
// a command accepted is not yet the plant moved, and a read after the write should read what it did.
func (c *conn) confirm(ctx context.Context, group uint8, index uint32, k string, want any) {
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) && ctx.Err() == nil {
		res, _ := c.m.Read(ctx, app.IndexRange(app.GV(group, 0), index, index))
		c.settle(res)
		c.mu.Lock()
		r, ok := c.last[k]
		c.mu.Unlock()
		if ok && same(r.value, want) {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func same(got, want any) bool {
	if g, ok := got.(float64); ok {
		if w, ok := want.(float64); ok {
			return math.Abs(g-w) <= math.Max(1e-6, math.Abs(w)*1e-6)
		}
	}
	return got == want
}

// octetsOf: a written text or bytes value, 1 to 255 octets as an octet string carries.
func octetsOf(v any) ([]byte, error) {
	var b []byte
	switch x := v.(type) {
	case string:
		b = []byte(x)
	case []byte:
		b = x
	default:
		return nil, fmt.Errorf("%v is not text or bytes", v)
	}
	if len(b) < 1 || len(b) > 255 {
		return nil, errors.New("an octet string is 1 to 255 octets")
	}
	return b, nil
}

// writeObject WRITEs a deadband, an octet string or a virtual terminal's output block, then reads the point back.
func (c *conn) writeObject(ctx context.Context, it *pb.Item, a address, v any) error {
	var h app.Header
	switch a.long {
	case "analog-deadband":
		f, err := number(v)
		if err != nil {
			return err
		}
		gv := app.G34V3
		switch it.GetWireType() {
		case pb.WireType_INT16:
			gv = app.G34V1
		case pb.WireType_INT32:
			gv = app.G34V2
		}
		if f < 0 || (gv != app.G34V3 && f != math.Round(f)) {
			return fmt.Errorf("%v is not a deadband (a positive number, whole for an integer)", v)
		}
		h = app.Ranged(gv, a.index, app.AnalogDeadband{Value: f})
	default:
		b, err := octetsOf(v)
		if err != nil {
			return err
		}
		// An octet string by its range, a virtual terminal's block by its port (an index prefix).
		h = app.Ranged(app.OctetStringGV(110, len(b)), a.index, app.OctetString{Data: b})
		if a.long == "virtual-terminal" {
			h = app.Indexed(app.OctetStringGV(112, len(b)), app.Object{Index: a.index, Value: app.OctetString{Data: b}})
		}
	}
	if _, err := c.m.Write(ctx, h); err != nil {
		return err
	}
	if a.long != "virtual-terminal" {
		res, _ := c.m.Read(ctx, app.IndexRange(app.GV(kinds[a.long].group, 0), a.index, a.index))
		c.settle(res)
	}
	return nil
}
