// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		err := c.writeOne(ctx, w)
		if err != nil && c.lost(err) {
			return nil, err
		}
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: err == nil}
		if err != nil {
			st.Error = err.Error()
		}
		out[i] = st
	}
	return out, nil
}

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
	case kindControl:
		o, err := optionsOf(it.GetOptionsJson())
		if err != nil {
			return err
		}
		return c.operate(ctx, a.ref, v, o)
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

// ctlModel: a control's model, read from the device once.
func (c *conn) ctlModel(ctx context.Context, ref iec.Ref) (iec.CtlModel, error) {
	k := ref.String()
	c.mu.Lock()
	m, ok := c.models[k]
	c.mu.Unlock()
	if ok {
		return m, nil
	}
	m, err := c.cl.ReadCtlModel(ctx, ref)
	if err != nil {
		return 0, fmt.Errorf("the control model of %s: %w", ref, err)
	}
	c.mu.Lock()
	c.models[k] = m
	c.mu.Unlock()
	return m, nil
}

// operate runs a control as its model says: direct, select (SBO) then operate, or with enhanced security select with
// value (SBOw) then operate and wait for the command termination. A failed operate after a select cancels it.
func (c *conn) operate(ctx context.Context, ref iec.Ref, v any, o tagOptions) error {
	model, err := c.ctlModel(ctx, ref)
	if err != nil {
		return err
	}
	if !model.IsControllable() {
		return fmt.Errorf("%s is status-only (its ctlModel is %s): it is not operated", ref, model)
	}
	ctlRef := iec.Ref{LD: ref.LD, LN: ref.LN, Path: append(append([]string(nil), ref.Path...), "Oper", "ctlVal"), FC: iec.FCCO}
	ts, err := c.typeOf(ctx, ctlRef)
	if err != nil {
		return fmt.Errorf("the control value of %s: %w", ref, err)
	}
	ctlVal, err := mmsValue(v, ts)
	if err != nil {
		return err
	}
	p, err := c.params(ctlVal, o)
	if err != nil {
		return err
	}
	cancel := func() {
		cctx, stop := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.timeout())
		defer stop()
		_ = c.cl.Cancel(cctx, ref, iec.CancelParams{CtlVal: p.CtlVal, Origin: p.Origin, OperTm: p.OperTm, Test: p.Test})
	}
	switch model {
	case iec.CtlModelDirectNormal:
		return explain(c.cl.Operate(ctx, ref, p))
	case iec.CtlModelSBONormal:
		if _, err := c.cl.Select(ctx, ref); err != nil {
			return fmt.Errorf("select: %w", explain(err))
		}
		if err := c.cl.Operate(ctx, ref, p); err != nil {
			cancel()
			return explain(err)
		}
		return nil
	case iec.CtlModelDirectEnhanced:
		_, err := c.cl.OperateWait(ctx, ref, p)
		return explain(err)
	case iec.CtlModelSBOEnhanced:
		if err := c.cl.SelectWithValue(ctx, ref, p); err != nil {
			return fmt.Errorf("select with value: %w", explain(err))
		}
		if _, err := c.cl.OperateWait(ctx, ref, p); err != nil {
			cancel()
			return explain(err)
		}
		return nil
	}
	return fmt.Errorf("%s has control model %s, which the gateway does not operate", ref, model)
}

// params: the operate's parameters from the point's options, else the connection's.
func (c *conn) params(ctlVal *mms.Value, o tagOptions) (iec.OperateParams, error) {
	cat := o.OrCat
	if cat == "" {
		cat = c.cfg.ControlOrCat
	}
	oc, err := orCat(cat)
	if err != nil {
		return iec.OperateParams{}, err
	}
	ident := o.OrIdent
	if ident == "" {
		ident = c.cfg.ControlIdent
	}
	if ident == "" {
		ident = "ModBee"
	}
	var check iec.CheckConditions
	if either(o.InterlockCheck, c.cfg.ControlCheckI) {
		check |= iec.CheckInterlockCheck
	}
	if either(o.SynchroCheck, c.cfg.ControlCheckS) {
		check |= iec.CheckSynchroCheck
	}
	p := iec.OperateParams{CtlVal: ctlVal, Origin: &iec.Origin{OrCat: oc, OrIdent: []byte(ident)}, Test: either(o.Test, c.cfg.ControlTest), Check: check}
	if o.OperateDelayMs > 0 {
		p.OperTm = time.Now().Add(time.Duration(o.OperateDelayMs) * time.Millisecond)
	}
	return p, nil
}

// explain: a refused control with the cause the server gave (LastApplError's AddCause).
func explain(err error) error {
	var ce *iec.ControlError
	if errors.As(err, &ce) && ce.LastApplError != nil {
		return fmt.Errorf("%w (the server's cause: %s)", err, ce.LastApplError.AddCause)
	}
	return err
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

// either: a point's yes or no, else the connection's.
func either(v string, def bool) bool {
	switch v {
	case "yes":
		return true
	case "no":
		return false
	}
	return def
}
