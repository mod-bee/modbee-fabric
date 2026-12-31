// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"errors"
	"fmt"
	"strings"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		pending, err := false, error(nil)
		if a, perr := parse(w.GetItem().GetAddress()); perr == nil && a.kind == kindControl {
			pending, err = c.command(ctx, w)
		} else {
			err = c.writeOne(ctx, w)
		}
		if err != nil && c.lost(err) {
			return nil, err
		}
		if st.Ok, st.Pending = err == nil, pending && err == nil; err != nil {
			st.Error, st.Cause = err.Error(), drv.CauseOf(err)
		}
		out[i] = st
	}
	return out, nil
}

// writeOne writes a point that is not a control.
func (c *conn) writeOne(ctx context.Context, w *pb.WriteItem) error {
	it := w.GetItem()
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	if !a.writable() {
		return fmt.Errorf("%s is not written", a.key())
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return err
	}
	switch a.kind {
	case kindData:
		ts, err := c.typeOf(ctx, a.ref)
		if err != nil {
			return err
		}
		mv, err := mmsValue(v, ts)
		if err != nil {
			return err
		}
		if a.ref.FC == iec.FCSE {
			return c.cl.SetEditSGValue(ctx, a.ref, mv)
		}
		return c.cl.Write(ctx, a.ref, mv)
	case kindDataSet:
		return c.writeDataSet(ctx, a, v)
	case kindDeleteFile:
		if b, ok := v.(bool); ok && !b {
			return nil // false: nothing to do
		}
		return c.cl.DeleteFile(ctx, a.name)
	case kindRenameFile:
		to, ok := v.(string)
		if !ok || strings.TrimSpace(to) == "" {
			return errors.New("a file is renamed by writing its new name")
		}
		return c.cl.RenameFile(ctx, a.name, strings.TrimSpace(to))
	case kindSettingGroup:
		if a.name == "confirm" {
			if b, ok := v.(bool); ok && !b {
				return nil
			}
			return c.cl.ConfirmEditSG(ctx, a.ld)
		}
		f, _, _, _, err := number(v)
		if err != nil || f < 0 || f > 255 || f != float64(uint8(f)) {
			return errors.New("a setting group is a number 1 to 255 (0 releases the edit)")
		}
		if a.name == "active" {
			return c.cl.SelectActiveSG(ctx, a.ld, uint8(f))
		}
		if f == 0 {
			return c.cl.CancelEditSG(ctx, a.ld)
		}
		return c.cl.SelectEditSG(ctx, a.ld, uint8(f))
	}
	return fmt.Errorf("%s is not written", a.key())
}

// writeDataSet: a data set's members written together (SetDataSetValues), from a JSON object of member references or
// a list in member order.
func (c *conn) writeDataSet(ctx context.Context, a address, v any) error {
	ds, err := c.cl.GetDataSet(ctx, a.ld, a.name)
	if err != nil {
		return err
	}
	values := make([]*mms.Value, len(ds.Members))
	for i, m := range ds.Members {
		var x any
		switch in := v.(type) {
		case map[string]any:
			e, ok := in[m.Ref.String()]
			if !ok {
				return fmt.Errorf("member %s is missing (a data set is written whole)", m.Ref)
			}
			x = e
		case []any:
			if len(in) != len(ds.Members) {
				return fmt.Errorf("the data set has %d members, not %d", len(ds.Members), len(in))
			}
			x = in[i]
		default:
			return errors.New("a data set is written as a JSON object of its members (or a list in their order)")
		}
		ts, err := c.typeOf(ctx, m.Ref)
		if err != nil {
			return err
		}
		mv, err := mmsValue(x, ts)
		if err != nil {
			return fmt.Errorf("%s: %w", m.Ref, err)
		}
		values[i] = mv
	}
	errs, err := c.cl.WriteDataSet(ctx, a.ld, a.name, values)
	if err != nil {
		return err
	}
	var bad []string
	for i, e := range errs {
		if e != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", ds.Members[i].Ref, e))
		}
	}
	if len(bad) > 0 {
		return errors.New("the server refused " + strings.Join(bad, "; "))
	}
	return nil
}
