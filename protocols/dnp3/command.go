// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// scheme is a cause of this driver's in the protocol's own numbers: a control's status code.
const scheme = "dnp3"

// statusWait: how long an output's status is waited for when the command does not say.
const statusWait = 3 * time.Second

// operateAll commands outputs in one request; those the outstation could not take in one (too many objects) are
// sent again one by one. Of a latch or a set-point it waits until the outstation reports the new status; one it does
// not report in time, and a pulse, which leaves no status, are pending: the outstation took the control, what it
// moves may still be on its way. A control with no answer is not repeated: it may have been executed.
func (c *conn) operateAll(ctx context.Context, mode client.CommandMode, cs []outputCmd) {
	cmds := make([]client.Command, len(cs))
	for i, ct := range cs {
		cmds[i] = ct.cmd
	}
	until := time.Now().Add(drv.Follow(drv.OptionsOf(ctx), statusWait))
	statuses, err := c.m.Operate(ctx, mode, cmds...)
	for i, ct := range cs {
		switch {
		case i < len(statuses) && statuses[i] == app.StatusSuccess:
			ct.st.Ok = true
		case len(cs) > 1 && err != nil && !lost(err) && (i >= len(statuses) || statuses[i] == app.StatusTooManyObjects):
			c.operateAll(ctx, mode, cs[i:i+1])
			continue
		case i < len(statuses):
			fails(ct.st, status(statuses[i]))
		default:
			fails(ct.st, c.unanswered(ct.a, err))
		}
		if ct.st.Ok {
			ct.st.Pending = ct.want == nil || !c.confirm(ctx, until, ct.a, ct.want)
		}
	}
}

func fails(st *pb.WriteStatus, err error) { st.Error, st.Cause = err.Error(), drv.CauseOf(err) }

// status is a control's status code as a refusal. An outstation, or a device behind it, switched to local says so.
func status(s app.CommandStatus) error {
	err := fmt.Errorf("the outstation refused it: %v", s)
	cause := &pb.CommandCause{Scheme: scheme, Code: strconv.Itoa(int(s)), Text: err.Error()}
	if s == app.StatusLocal || s == app.StatusDownstreamLocal {
		cause.Place = "local"
	}
	return &drv.CommandError{Cause: cause, Err: err}
}

// unanswered is a control's error without a status. No answer to it is a lost connection, which the host redials.
func (c *conn) unanswered(a address, err error) error {
	var ce *dnp3.CommandError
	switch {
	case err == nil:
		return drv.Refusal(drv.CauseRefused, "the outstation refused it")
	case errors.As(err, &ce):
		return status(ce.Status)
	case lost(err):
		c.once.Do(func() { c.failed <- fmt.Errorf("the outstation at %s did not answer a control: %w", c.where, err) })
		return drv.Refusal(drv.CauseNoAnswer, "the outstation did not answer the control of %s", a.key())
	case errors.Is(err, dnp3.ErrOutcomeUnknown), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return drv.Refusal(drv.CauseNoAnswer, "the outstation did not answer the control of %s", a.key())
	}
	return drv.Refusal(drv.CauseRefused, "the outstation refused it: %v", err)
}

// confirm reads the output's status back until the outstation reports what was commanded (true), or `until` passes: a
// control accepted is not yet the plant moved, and a read after the write should read what it did.
func (c *conn) confirm(ctx context.Context, until time.Time, a address, want any) bool {
	for pause := 150 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		res, _ := c.m.Read(ctx, app.IndexRange(app.GV(kinds[a.long].group, 0), a.index, a.index))
		c.settle(res)
		c.mu.Lock()
		r, ok := c.last[a.key()]
		c.mu.Unlock()
		if ok && same(r.value, want) {
			return true
		}
		left := time.Until(until)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(pause, left)):
		}
	}
}

// selection is an output selected: what its operate sends.
type selection struct {
	ct    outputCmd
	mode  client.CommandMode
	value any
}

// Step carries out one step of a command (drv.Stepper). An outstation keeps a selection only for the request that
// follows it (IEEE 1815 4.4.4.3), which the reads of the points would come between: a SELECT asks it whether it takes
// the control and is not held in the device, and the OPERATE selects again and operates in one turn. DNP3 has no
// request that lets a selection go, so a CANCEL sends nothing: it lapses in the outstation.
func (c *conn) Step(ctx context.Context, req *pb.CommandRequest, send func(*pb.CommandEvent) error) error {
	it, step := req.GetCommand().GetItem(), req.GetStep()
	st := &pb.WriteStatus{}
	if h := req.GetHandle(); h != "" || step == pb.CommandStep_CANCEL {
		a, err := parse(it.GetAddress())
		if err != nil {
			return send(drv.Failed(err))
		}
		v, _ := drv.FromValue(req.GetCommand().GetValue())
		s, err := c.take(h, a, v, step == pb.CommandStep_OPERATE)
		if err != nil {
			return send(drv.Failed(err))
		}
		if step == pb.CommandStep_CANCEL {
			return send(&pb.CommandEvent{Stage: pb.CommandStage_CANCELLED})
		}
		s.ct.st = st
		return c.follow(ctx, s.ct, s.mode, send)
	}
	ct, mode, output, err := c.commandOf(it, req.GetCommand().GetValue(), st)
	if err != nil {
		return send(drv.Failed(err))
	}
	if !output {
		return drv.PlainStep(req, send, func(items []*pb.WriteItem) ([]*pb.WriteStatus, error) { return c.Write(ctx, items) })
	}
	if step == pb.CommandStep_OPERATE {
		return c.follow(ctx, ct, mode, send)
	}
	if mode == client.SelectBeforeOperate {
		if err := c.sel(ctx, ct); err != nil {
			return send(drv.Failed(err))
		}
	}
	v, _ := drv.FromValue(req.GetCommand().GetValue())
	return send(&pb.CommandEvent{Stage: pb.CommandStage_SELECTED, Handle: c.hold(selection{ct: ct, mode: mode, value: v})})
}

// follow operates and tells the control's end when the outstation reports the output's new status.
func (c *conn) follow(ctx context.Context, ct outputCmd, mode client.CommandMode, send func(*pb.CommandEvent) error) error {
	until := time.Now().Add(drv.Follow(drv.OptionsOf(ctx), statusWait))
	statuses, err := c.m.Operate(ctx, mode, ct.cmd)
	switch {
	case len(statuses) == 1 && statuses[0] != app.StatusSuccess:
		return send(drv.Failed(status(statuses[0])))
	case len(statuses) != 1 || err != nil:
		return send(drv.Failed(c.unanswered(ct.a, err)))
	}
	if err := send(&pb.CommandEvent{Stage: pb.CommandStage_ACCEPTED}); err != nil {
		return err
	}
	if ct.want == nil || !c.confirm(ctx, until, ct.a, ct.want) {
		return nil
	}
	return send(&pb.CommandEvent{Stage: pb.CommandStage_FINISHED})
}

// sel asks the outstation whether it takes the control: a SELECT, whose answer repeats it with a status.
func (c *conn) sel(ctx context.Context, ct outputCmd) error {
	gv := ct.cmd.GV
	if gv == 0 {
		gv = app.G12V1
	}
	res, err := c.m.Request(ctx, app.FuncSelect, app.Indexed(gv, app.Object{Index: ct.cmd.Index, Value: ct.cmd.Value}))
	if res != nil {
		for _, h := range res.Headers() {
			for _, o := range h.Objects {
				var s app.CommandStatus
				switch v := o.Value.(type) {
				case app.CROB:
					s = v.Status
				case app.AnalogOutput:
					s = v.Status
				default:
					continue
				}
				if s != app.StatusSuccess {
					return status(s)
				}
				if err == nil {
					return nil
				}
			}
		}
	}
	return c.unanswered(ct.a, err)
}

// hold keeps a selection under a new handle; one held for the same output before gives way to it.
func (c *conn) hold(s selection) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.selected == nil {
		c.selected = map[string]selection{}
	}
	for k, old := range c.selected {
		if old.ct.a.key() == s.ct.a.key() {
			delete(c.selected, k)
		}
	}
	c.selected[h] = s
	return h
}

// take lets the output's selection go and returns it; one of another value (sameValue) stays held.
func (c *conn) take(h string, a address, v any, sameValue bool) (selection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.selected[h]
	switch {
	case !ok || s.ct.a.key() != a.key():
		return s, drv.Refusal(drv.CauseNotSelected, "%s is not selected: the selection ran out, was cancelled or ended with the link", a.key())
	case sameValue && fmt.Sprint(s.value) != fmt.Sprint(v):
		return s, drv.Refusal(drv.CauseMismatch, "%s was selected with %v, not %v", a.key(), s.value, v)
	}
	delete(c.selected, h)
	return s, nil
}
