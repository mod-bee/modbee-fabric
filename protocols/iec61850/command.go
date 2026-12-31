// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// scheme is a cause of this driver's in the protocol's own numbers: IEC 61850-7-2's AddCause.
const scheme = "iec61850"

// sequence is one control sequence on a controllable object: selected as its control model says, then operated or
// cancelled with the same parameters (IEC 61850-7-2 20.5.2: value, originator, control number, test).
type sequence struct {
	address string
	ref     iec.Ref
	model   iec.CtlModel
	p       iec.OperateParams
	value   any
	// operating: the operate went out; the sequence is kept until its end is told, so that a cancel can still name it.
	operating bool
}

// selects: the control model keeps a selection in the device.
func selects(m iec.CtlModel) bool { return m == iec.CtlModelSBONormal || m == iec.CtlModelSBOEnhanced }

// terminates: the control model reports the end of a command (CommandTermination).
func terminates(m iec.CtlModel) bool {
	return m == iec.CtlModelDirectEnhanced || m == iec.CtlModelSBOEnhanced
}

// Step carries out one step of a command (drv.Stepper). A point that is not a control has no steps: it is written.
func (c *conn) Step(ctx context.Context, req *pb.CommandRequest, send func(*pb.CommandEvent) error) error {
	a, err := parse(req.GetCommand().GetItem().GetAddress())
	if err != nil {
		return send(drv.Failed(err))
	}
	if a.kind != kindControl {
		return drv.PlainStep(req, send, func(items []*pb.WriteItem) ([]*pb.WriteStatus, error) { return c.Write(ctx, items) })
	}
	fail := func(err error) error {
		if c.lost(err) {
			return err
		}
		return send(drv.Failed(err))
	}
	switch req.GetStep() {
	case pb.CommandStep_SELECT:
		s, err := c.sequenceOf(ctx, req.GetCommand(), req.GetOptions())
		if err != nil {
			return fail(err)
		}
		if err := c.sel(ctx, s); err != nil {
			return fail(err)
		}
		e := &pb.CommandEvent{Stage: pb.CommandStage_SELECTED, Handle: c.keep(s), DeviceHeld: selects(s.model)}
		if e.DeviceHeld {
			e.HeldMs = c.selectionTime(ctx, s.ref)
		}
		return send(e)
	case pb.CommandStep_CANCEL:
		s := c.take(req.GetHandle(), a)
		if s == nil {
			return fail(notSelected(a))
		}
		if selects(s.model) || s.operating || !s.p.OperTm.IsZero() {
			if err := c.cancel(ctx, s); err != nil {
				return fail(err)
			}
		}
		return send(&pb.CommandEvent{Stage: pb.CommandStage_CANCELLED})
	}
	var s *sequence
	if h := req.GetHandle(); h == "" {
		if s, err = c.sequenceOf(ctx, req.GetCommand(), req.GetOptions()); err == nil {
			err = c.sel(ctx, s)
		}
		if err != nil {
			return fail(err)
		}
	} else {
		v, err := drv.FromValue(req.GetCommand().GetValue())
		if err != nil {
			return fail(err)
		}
		if s, err = c.operating(h, a, v); err != nil {
			return fail(err)
		}
		defer c.take(h, a)
	}
	_, err = c.operate(ctx, s, func() error { return send(&pb.CommandEvent{Stage: pb.CommandStage_ACCEPTED}) }, func() error {
		return send(&pb.CommandEvent{Stage: pb.CommandStage_FINISHED})
	})
	if err != nil {
		return fail(err)
	}
	return nil
}

// command is a control's write: every step its control model has, one after the other. pending: the device took it and
// did not report its end in the time given, which is no failure (it may still move).
func (c *conn) command(ctx context.Context, w *pb.WriteItem) (pending bool, err error) {
	s, err := c.sequenceOf(ctx, w, drv.OptionsOf(ctx))
	if err != nil {
		return false, err
	}
	if err := c.sel(ctx, s); err != nil {
		return false, err
	}
	return c.operate(ctx, s, func() error { return nil }, func() error { return nil })
}

// sequenceOf: the control sequence a command's point, value and options make.
func (c *conn) sequenceOf(ctx context.Context, w *pb.WriteItem, co *pb.CommandOptions) (*sequence, error) {
	it := w.GetItem()
	a, err := parse(it.GetAddress())
	if err != nil {
		return nil, err
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return nil, err
	}
	o, err := optionsOf(it.GetOptionsJson())
	if err != nil {
		return nil, err
	}
	model, err := c.ctlModel(ctx, a.ref)
	if err != nil {
		return nil, err
	}
	if !model.IsControllable() {
		return nil, fmt.Errorf("%s is status-only (its ctlModel is %s): it is not operated", a.ref, model)
	}
	ts, err := c.typeOf(ctx, iec.Ref{LD: a.ref.LD, LN: a.ref.LN, Path: append(append([]string(nil), a.ref.Path...), "Oper", "ctlVal"), FC: iec.FCCO})
	if err != nil {
		return nil, fmt.Errorf("the control value of %s: %w", a.ref, err)
	}
	ctlVal, err := mmsValue(v, ts)
	if err != nil {
		return nil, err
	}
	p, err := c.params(ctlVal, o, co)
	if err != nil {
		return nil, err
	}
	return &sequence{address: a.key(), ref: a.ref, model: model, p: p, value: v}, nil
}

// sel selects as the control model says (a direct control: nothing to select).
func (c *conn) sel(ctx context.Context, s *sequence) error {
	var err error
	switch s.model {
	case iec.CtlModelSBONormal:
		_, err = c.cl.Select(ctx, s.ref)
	case iec.CtlModelSBOEnhanced:
		err = c.cl.SelectWithValue(ctx, s.ref, s.p)
	case iec.CtlModelDirectNormal, iec.CtlModelDirectEnhanced:
		return nil
	default:
		return fmt.Errorf("%s has control model %s, which the gateway does not operate", s.ref, s.model)
	}
	if err != nil {
		return c.refused(ctx, s, "select", err)
	}
	return nil
}

// operate sends the operate; `accepted` runs once the device took it. With enhanced security it then follows the
// command to its termination until ctx ends: `finished` runs at a positive one, a negative one is an error, none in
// time is pending. With normal security a device reports no end: pending. A selection a refused operate leaves behind
// is let go; one whose operate had no answer is not touched, the device may be moving.
func (c *conn) operate(ctx context.Context, s *sequence, accepted, finished func() error) (pending bool, err error) {
	var ended *mms.ReportWatch
	if terminates(s.model) {
		domain, item, err := iec.Ref{LD: s.ref.LD, LN: s.ref.LN, Path: append(append([]string(nil), s.ref.Path...), "Oper"), FC: iec.FCCO}.ToMMS()
		if err != nil {
			return false, err
		}
		ended, err = c.cl.MMS().WatchReports(mms.ReportWatchOptions{Variables: []mms.ObjectName{
			{Scope: mms.ObjectScopeDomain, Domain: mms.DomainID(c.cfg.iedName()) + domain, ItemID: item}}})
		if err != nil {
			return false, err
		}
		defer ended.Close()
	}
	octx, stop := context.WithTimeout(ctx, c.cfg.timeout())
	err = c.cl.Operate(octx, s.ref, s.p)
	stop()
	if err != nil {
		err = c.refused(ctx, s, "operate", err)
		if selects(s.model) && drv.CauseOf(err).GetCode() != drv.CauseNoAnswer {
			_ = c.cancel(context.WithoutCancel(ctx), s)
		}
		return false, err
	}
	if err := accepted(); err != nil {
		return false, err
	}
	if ended == nil {
		return true, nil
	}
	for {
		select {
		case r, ok := <-ended.Reports():
			if !ok {
				return false, iec.ErrClosed
			}
			mine, add := termination(r, s.p.CtlNum)
			if !mine {
				continue
			}
			if add == nil {
				return false, finished()
			}
			return false, c.caused(ctx, s, *add, fmt.Errorf("%s was ended by the device: %s", s.ref, *add))
		case <-ctx.Done():
			return true, nil
		}
	}
}

// cancel lets the selection go, or stops the command under way, with the sequence's own parameters.
func (c *conn) cancel(ctx context.Context, s *sequence) error {
	ctx, stop := context.WithTimeout(ctx, c.cfg.timeout())
	defer stop()
	err := c.cl.Cancel(ctx, s.ref, iec.CancelParams{CtlVal: s.p.CtlVal, Origin: s.p.Origin, CtlNum: s.p.CtlNum, CtlNumSet: true, OperTm: s.p.OperTm, Test: s.p.Test})
	if err != nil {
		return c.refused(ctx, s, "cancel", err)
	}
	return nil
}

// termination reads a CommandTermination (IEC 61850-8-1: an InformationReport of the Oper, preceded by a LastApplError
// when negative): whether it ends the command numbered ctlNum, and the AddCause of a negative one.
func termination(r *mms.InformationReportIndication, ctlNum uint8) (mine bool, add *iec.AddCause) {
	mine = true
	for i, v := range r.Variables {
		if i >= len(r.Values) || r.Values[i] == nil {
			continue
		}
		m, ok := r.Values[i].Structure()
		if !ok {
			continue
		}
		if v.Scope == mms.ObjectScopeVMD && v.ItemID == "LastApplError" {
			cause := iec.AddCauseUnknown
			if len(m) > 3 {
				if n, ok := m[len(m)-1].Int32(); ok {
					cause = iec.AddCause(n)
				}
			}
			add = &cause
			continue
		}
		// Oper: ctlVal, operTm where the type has it, origin (a structure), then ctlNum.
		for j := 1; j+1 < len(m); j++ {
			if m[j].Type() != mms.ValueTypeStructure {
				continue
			}
			if n, ok := m[j+1].Uint64(); ok && n != uint64(ctlNum) {
				mine = false
			}
			break
		}
	}
	return mine, add
}

// refused is a step's failure with its cause: the device's AddCause, unknown (0) when it refused without one, or no
// answer at all, after which nobody knows whether the device acted.
func (c *conn) refused(ctx context.Context, s *sequence, step string, err error) error {
	var ce *iec.ControlError
	switch {
	case errors.Is(err, iec.ErrClosed), errors.Is(err, mms.ErrClosed):
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return drv.Refusal(drv.CauseNoAnswer, "%s of %s was not answered", step, s.ref)
	case errors.As(err, &ce):
		add := iec.AddCauseUnknown
		if ce.LastApplError != nil {
			add = ce.LastApplError.AddCause
			err = fmt.Errorf("%s: %w (the server's cause: %s)", step, err, add)
		} else {
			err = fmt.Errorf("%s: %w", step, err)
		}
		return c.caused(ctx, s, add, err)
	}
	return fmt.Errorf("%s: %w", step, err)
}

func (c *conn) caused(ctx context.Context, s *sequence, add iec.AddCause, err error) error {
	cause := &pb.CommandCause{Scheme: scheme, Code: strconv.Itoa(int(add)), Text: err.Error()}
	if add == iec.AddCauseBlocked || add == iec.AddCauseUnknown {
		cause.Place = c.place(ctx, s.ref)
	}
	return &drv.CommandError{Cause: cause, Err: err}
}

// place is who has control of a control's logical node when it is not the one who commands: "local" while the node or
// its logical device is switched to local (Loc), "station" while control is the station's (LocSta), "" when neither
// is set or the device models neither.
func (c *conn) place(ctx context.Context, ref iec.Ref) string {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	for _, at := range []struct{ object, place string }{{"Loc", "local"}, {"LocSta", "station"}} {
		for _, ln := range []string{ref.LN, "LLN0"} {
			v, err := c.cl.ReadRaw(ctx, iec.Ref{LD: ref.LD, LN: ln, Path: []string{at.object, "stVal"}, FC: iec.FCST})
			if err != nil || v == nil {
				continue
			}
			if on, ok := v.Bool(); ok && on {
				return at.place
			}
		}
	}
	return ""
}

// selectionTime is how long the device keeps a selection of the control (CF sboTimeout), 0 when it does not say.
func (c *conn) selectionTime(ctx context.Context, ref iec.Ref) uint32 {
	k := ref.String()
	c.mu.Lock()
	ms, ok := c.heldMs[k]
	c.mu.Unlock()
	if ok {
		return ms
	}
	if v, err := c.cl.ReadRaw(ctx, iec.Ref{LD: ref.LD, LN: ref.LN, Path: append(append([]string(nil), ref.Path...), "sboTimeout"), FC: iec.FCCF}); err == nil && v != nil {
		if n, ok := v.Uint64(); ok && n < 1<<32 {
			ms = uint32(n)
		}
	}
	c.mu.Lock()
	c.heldMs[k] = ms
	c.mu.Unlock()
	return ms
}

// ---- the selections held on this association ----------------------------------------------------------------------

func newHandle() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func notSelected(a address) error {
	return drv.Refusal(drv.CauseNotSelected, "%s is not selected: the selection ran out, was cancelled or ended with the link", a.key())
}

// keep holds a sequence under a new handle; one held for the same control before gives way to it, as in the device.
func (c *conn) keep(s *sequence) string {
	h := newHandle()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, old := range c.selected {
		if old.address == s.address && !old.operating {
			delete(c.selected, k)
		}
	}
	c.selected[h] = s
	return h
}

// take lets a held sequence of the point go and returns it; nil when the handle holds none.
func (c *conn) take(h string, a address) *sequence {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.selected[h]
	if s == nil || s.address != a.key() {
		return nil
	}
	delete(c.selected, h)
	return s
}

// operating is the held sequence an operate of v belongs to, marked as operating.
func (c *conn) operating(h string, a address, v any) (*sequence, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.selected[h]
	if s == nil || s.address != a.key() || s.operating {
		return nil, notSelected(a)
	}
	if fmt.Sprint(s.value) != fmt.Sprint(v) {
		return nil, drv.Refusal(drv.CauseMismatch, "%s was selected with %v, not %v", a.key(), s.value, v)
	}
	s.operating = true
	return s, nil
}

// nextCtlNum numbers this association's control sequences, 1 to 255.
func (c *conn) nextCtlNum() uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctlNum++; c.ctlNum == 0 {
		c.ctlNum = 1
	}
	return c.ctlNum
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

// params: the operate's parameters: what the command says, else the point's options, else the connection's. The
// originator category is who commands (the command's), unless the point or the connection sets one of its own.
func (c *conn) params(ctlVal *mms.Value, o tagOptions, co *pb.CommandOptions) (iec.OperateParams, error) {
	cat := o.OrCat
	if cat == "" {
		cat = c.cfg.ControlOrCat
	}
	oc, err := orCat(cat)
	if err != nil {
		return iec.OperateParams{}, err
	}
	if cat == "" && co.GetOrigin() != pb.CommandOrigin_ORIGIN_UNSPECIFIED {
		oc = iec.OrCat(co.GetOrigin())
	}
	ident := co.GetIdent()
	if ident == "" {
		ident = o.OrIdent
	}
	if ident == "" {
		ident = c.cfg.ControlIdent
	}
	if ident == "" {
		ident = "ModBee"
	}
	var check iec.CheckConditions
	if drv.Chosen(co.GetInterlockCheck(), either(o.InterlockCheck, c.cfg.ControlCheckI)) {
		check |= iec.CheckInterlockCheck
	}
	if drv.Chosen(co.GetSynchroCheck(), either(o.SynchroCheck, c.cfg.ControlCheckS)) {
		check |= iec.CheckSynchroCheck
	}
	p := iec.OperateParams{CtlVal: ctlVal, Origin: &iec.Origin{OrCat: oc, OrIdent: []byte(ident)}, CtlNum: c.nextCtlNum(), CtlNumSet: true,
		Test: drv.Chosen(co.GetTest(), either(o.Test, c.cfg.ControlTest)), Check: check}
	if o.OperateDelayMs > 0 {
		p.OperTm = time.Now().Add(time.Duration(o.OperateDelayMs) * time.Millisecond)
	}
	return p, nil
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
