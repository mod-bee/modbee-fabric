// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"errors"
	"strconv"
	"time"

	gomodbus "github.com/otfabric/go-modbus"
	"github.com/otfabric/go-modbus/batch"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Read reads the points once, through a plan made for them.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan: a scan's points parsed and packed once — the data tables' through go-modbus's batch planner (neighbours
// in one request, per unit and table, within the connection's limits), the device's other functions one request per
// value they share.
type readPlan struct {
	c     *conn
	items []*pb.Item
	bad   []int
	batch *batch.Plan
	// at: the index in items of each of the batch's points, in the batch's order.
	at   []int
	rest []point
	// sun: the SunSpec model points, read through the device's model map.
	sun []point
	// all: the points of every device (unit 0 of a serial line), which nobody answers for.
	all []point
	err error
}

// Plan parses the points' addresses and compiles their requests. A point whose address the device cannot have, or
// that the planner refuses (it spans a block boundary), is bad at every read.
func (c *conn) Plan(items []*pb.Item) drv.ReadPlan {
	p := &readPlan{c: c, items: items}
	var planned []batch.Item
	for i, it := range items {
		a, total, err := validate(it)
		var u uint8
		if err == nil {
			u, err = c.unitOf(a)
		}
		if err != nil {
			p.bad = append(p.bad, i)
			continue
		}
		if c.everybody(u) {
			p.all = append(p.all, point{i: i, it: it, a: a, u: u})
			continue
		}
		if a.Table.planned() {
			planned = append(planned, batch.Item{Name: strconv.Itoa(i), UnitID: u, FC: readFunction(a.Table), Addr: uint16(a.Number - 1), Count: uint16(total)})
			continue
		}
		if a.Table == SunSpec {
			p.sun = append(p.sun, point{i: i, it: it, a: a, u: u})
			continue
		}
		p.rest = append(p.rest, point{i: i, it: it, a: a, u: u, n: total})
	}
	for len(planned) > 0 {
		bp, err := batch.Compile(planned, c.opts)
		var ve *batch.ValidationError
		if err == nil {
			p.batch = bp
			break
		}
		if !errors.As(err, &ve) || ve.Index < 0 {
			p.err = err
			return p
		}
		i, _ := strconv.Atoi(planned[ve.Index].Name)
		p.bad = append(p.bad, i)
		planned = append(planned[:ve.Index:ve.Index], planned[ve.Index+1:]...)
	}
	p.at = make([]int, len(planned))
	for k, b := range planned {
		p.at[k], _ = strconv.Atoi(b.Name)
	}
	return p
}

func (p *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	if p.err != nil {
		return nil, p.err
	}
	now := time.Now().UnixMilli()
	out := make([]*pb.Value, len(p.items))
	for _, i := range p.bad {
		out[i] = drv.Bad(p.items[i].GetItemId(), drv.QualityBad, now)
	}
	for _, pt := range p.all {
		out[pt.i] = p.c.wasSent(pt, now)
	}
	if err := p.readPlanned(ctx, out); err != nil {
		return nil, err
	}
	if err := p.c.readFunctions(ctx, p.rest, out); err != nil {
		return nil, err
	}
	if err := p.c.readSunSpec(ctx, p.sun, out); err != nil {
		return nil, err
	}
	for i, it := range p.items {
		if out[i] == nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
		}
	}
	return out, nil
}

// readPlanned reads the data tables' points. A request the device refuses makes its points bad; any other failure is
// the connection's.
func (p *readPlan) readPlanned(ctx context.Context, out []*pb.Value) error {
	if p.batch == nil {
		return nil
	}
	res, err := p.batch.Execute(ctx, reader{p.c})
	if res == nil {
		return err
	}
	// Each value is stamped when the answer of the (last) window that held it came, not when the whole batch ended.
	ts := time.Now().UnixMilli()
	answered := make([]time.Time, len(res.Items))
	for _, w := range res.Windows {
		for _, k := range w.Items {
			if k >= 0 && k < len(answered) && w.Finished.After(answered[k]) {
				answered[k] = w.Finished
			}
		}
	}
	for k, r := range res.Items {
		i := p.at[k]
		it := p.items[i]
		id := it.GetItemId()
		ts := ts
		if !answered[k].IsZero() {
			ts = answered[k].UnixMilli()
		}
		if r.State != batch.OK {
			if r.State == batch.NotAttempted || !refused(r.Err) {
				if err == nil {
					err = r.Err
				}
				return err // the connection failed
			}
			out[i] = drv.Bad(id, drv.QualityBad, ts)
			continue
		}
		var val any
		var derr error
		if r.Bits != nil {
			val = r.Bits[0]
			if drv.Count(it) > 1 {
				vals := make([]any, len(r.Bits))
				for j, b := range r.Bits {
					vals[j] = b
				}
				val = vals
			}
		} else {
			val, derr = p.c.decode(it, r.Registers)
		}
		if derr != nil {
			out[i] = drv.Bad(id, drv.QualityBad, ts)
			continue
		}
		out[i] = drv.ToValue(id, val, ts)
	}
	return nil
}

// reader is the batch's way to the device: through the connection, so a failed request retires a shared line.
type reader struct{ c *conn }

func (r reader) ReadRegisters(ctx context.Context, u uint8, addr, n uint16, kind gomodbus.RegType) ([]uint16, error) {
	v, err := r.c.line.cl.ReadRegisters(ctx, u, addr, n, kind)
	return v, r.c.failed(err)
}

func (r reader) ReadCoils(ctx context.Context, u uint8, addr, n uint16) ([]bool, error) {
	v, err := r.c.line.cl.ReadCoils(ctx, u, addr, n)
	return v, r.c.failed(err)
}

func (r reader) ReadDiscreteInputs(ctx context.Context, u uint8, addr, n uint16) ([]bool, error) {
	v, err := r.c.line.cl.ReadDiscreteInputs(ctx, u, addr, n)
	return v, r.c.failed(err)
}
