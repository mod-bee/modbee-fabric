// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/telecontrol"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// scheme is a cause of this driver's in the protocol's own numbers: the cause of transmission of a negative answer.
const scheme = "iec60870"

// returnInfo: how long a command's return information is waited for when the command does not say.
const returnInfo = 2 * time.Second

// sequence is one command on a point: its select (S/E = 1) when it has one, its execute (S/E = 0) or its deactivation.
type sequence struct {
	a     addr
	kind  string
	value any
	sel   bool
	timed bool
	// make is the command as a select or an execute; nil for a parameter, which has neither.
	make  func(sel bool, at time.Time) asdu.InformationObject
	param asdu.InformationObject
}

func (s *sequence) object(sel bool) asdu.InformationObject {
	at := time.Time{}
	if s.timed {
		at = time.Now()
	}
	return s.make(sel, at)
}

// sequenceOf: the command a point's write is.
func (c *Conn) sequenceOf(it *pb.Item, a addr, o opts, v any) (*sequence, error) {
	kind := o.command
	var reported asdu.TypeID
	if kind == "" || parameterKind[kind] != 0 {
		reported = c.reportedType(a.key(), time.Now().Add(c.cfg.timeout()))
	}
	if kind == "" {
		var err error
		if kind, err = commandOf(reported, it.GetWireType()); err != nil {
			return nil, err
		}
	}
	ioa := a.ioa
	if o.commandAddress != 0 {
		ioa = o.commandAddress
	}
	s := &sequence{a: a, kind: kind, value: v}
	var err error
	if parameterKind[kind] != 0 || kind == cmdActivation {
		s.param, err = parameter(kind, ioa, reported, it.GetWireType(), v)
		return s, err
	}
	if s.make, err = build(kind, ioa, v, o.qualifier); err != nil {
		return nil, err
	}
	s.sel = c.cfg.Control == "select-execute"
	if o.sel != nil {
		s.sel = *o.sel
	}
	if kind == cmdBitstring {
		s.sel = false // a bitstring command has no select
	}
	s.timed = c.cfg.CommandTime
	if o.timeTag != nil {
		s.timed = *o.timeTag
	}
	return s, nil
}

// sel selects the point on the station, when the point is commanded with a select.
func (c *Conn) sel(ctx context.Context, s *sequence) error {
	if !s.sel {
		return nil
	}
	if err := c.st.Command(ctx, s.a.ca, s.object(true)); err != nil {
		return answered("select", s, err)
	}
	return nil
}

// execute sends the command and, once the station confirmed it (`accepted`), waits for its end: the point reported in
// the state commanded (its return information). A station's activation termination does not show that state: many send
// it with the confirmation. A negative termination is an error; no end in the time given is pending, which is no
// failure: what was commanded may still move. A selection a refused execute leaves behind is let go; after no answer nothing
// more is sent.
func (c *Conn) execute(ctx context.Context, s *sequence, accepted func() error) (pending bool, err error) {
	if s.param != nil { // confirmed, with no return information to wait for
		if err := c.st.Parameter(ctx, s.a.ca, s.param); err != nil {
			return false, answered("", s, err)
		}
		return false, accepted()
	}
	object := s.object(false)
	shown, ended := make(chan struct{}, 1), make(chan *asdu.ASDU, 1)
	stop := c.Listen(func(k string, r Report) {
		if k == s.a.key() && s.shownBy(r) {
			select {
			case shown <- struct{}{}:
			default:
			}
		}
	})
	defer stop()
	unwatch := c.terminations(func(a *asdu.ASDU) {
		if a.Type == asdu.New(asdu.CauseActivation, s.a.ca, object).Type && len(a.Objects) > 0 && a.Objects[0].Address() == object.Address() &&
			(a.CommonAddr == s.a.ca || s.a.ca == asdu.Broadcast) {
			select {
			case ended <- a:
			default:
			}
		}
	})
	defer unwatch()
	if err := c.st.Command(ctx, s.a.ca, object); err != nil {
		err = answered("execute", s, err)
		if s.sel && drv.CauseOf(err).GetScheme() == scheme {
			_ = c.deselect(context.WithoutCancel(ctx), s)
		}
		return false, err
	}
	if err := accepted(); err != nil {
		return false, err
	}
	late := time.NewTimer(drv.Follow(drv.OptionsOf(ctx), returnInfo))
	defer late.Stop()
	for {
		select {
		case <-shown:
			return false, nil
		case a := <-ended:
			if a.Negative {
				return false, negative(a)
			}
		case <-late.C:
			return true, nil
		case <-ctx.Done():
			return true, nil
		case <-c.done:
			return true, nil
		}
	}
}

// deselect deactivates the command: the station lets its selection go.
func (c *Conn) deselect(ctx context.Context, s *sequence) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	return answered("cancel", s, c.st.Deactivate(ctx, s.a.ca, s.object(true)))
}

// shownBy: a report shows what was commanded. A single or double command has arrived when the point is in its state (a
// point between its ends has not); of the others any report is the station's return information.
func (s *sequence) shownBy(r Report) bool {
	var on bool
	switch s.kind {
	case cmdSingle, cmdDouble:
		on = commandsOn(s.kind, s.value)
	case cmdStep, cmdBitstring:
		return true
	default:
		got, err := numeric(r.Value)
		want, err2 := numeric(s.value)
		return err != nil || err2 != nil || math.Abs(got-want) <= math.Max(1e-3, math.Abs(want)*1e-3)
	}
	if r.Coded {
		code, err := numeric(r.Value)
		return err == nil && code == float64(map[bool]int{true: 2, false: 1}[on])
	}
	is, err := drv.Truthy(r.Value)
	return err != nil || is == on
}

// commandsOn: the value commands ON: of a double command written as its code 2, else what is not off or 0.
func commandsOn(kind string, v any) bool {
	if _, bit := v.(bool); !bit && kind == cmdDouble {
		n, err := numeric(v)
		return err == nil && n == 2
	}
	on, _ := drv.Truthy(v)
	return on
}

// answered is a request's failure with its cause: the station's negative answer, or none at all after which nobody
// knows whether the station acted.
func answered(step string, s *sequence, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		what := s.a.key()
		if step != "" {
			what = step + " of " + what
		}
		return drv.Refusal(drv.CauseNoAnswer, "the station did not answer the %s", what)
	}
	if errors.Is(err, iec104.ErrPending) || errors.Is(err, telecontrol.ErrPending) {
		return drv.Refusal(drv.CauseRefused, "nothing was sent to %s: the station has not answered an earlier command to it", s.a.key())
	}
	return refused(err)
}

// terminations passes on every activation termination the station sends; the returned func stops it.
func (c *Conn) terminations(l func(*asdu.ASDU)) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terms == nil {
		c.terms = map[int]func(*asdu.ASDU){}
	}
	c.termID++
	id := c.termID
	c.terms[id] = l
	return func() {
		c.mu.Lock()
		delete(c.terms, id)
		c.mu.Unlock()
	}
}

// ended tells those who wait that a command of the station has come to its end.
func (c *Conn) ended(a *asdu.ASDU) {
	c.mu.Lock()
	ls := make([]func(*asdu.ASDU), 0, len(c.terms))
	for _, l := range c.terms {
		ls = append(ls, l)
	}
	c.mu.Unlock()
	for _, l := range ls {
		l(a)
	}
}

// Step carries out one step of a command (drv.Stepper), for the stations of 101 and 104: a select with S/E = 1, its
// execute, its deactivation. What is no point's command (a function, a file) is written.
func (c *Conn) Step(ctx context.Context, req *pb.CommandRequest, send func(*pb.CommandEvent) error) error {
	a, err := parse(req.GetCommand().GetItem().GetAddress())
	if err != nil {
		return send(drv.Failed(err))
	}
	if a.kind != kindPoint {
		return drv.PlainStep(req, send, func(items []*pb.WriteItem) ([]*pb.WriteStatus, error) { return c.Write(ctx, items) })
	}
	if err := c.silent(); err != nil {
		return send(drv.Failed(drv.Refusal(drv.CauseNoAnswer, "%v", err)))
	}
	v, err := drv.FromValue(req.GetCommand().GetValue())
	if err != nil && req.GetStep() != pb.CommandStep_CANCEL {
		return send(drv.Failed(err))
	}
	var s *sequence
	switch h := req.GetHandle(); {
	case h != "":
		if s = c.take(h, a, v, req.GetStep() == pb.CommandStep_OPERATE); s == nil {
			return send(drv.Failed(c.unheld(h, a, v)))
		}
	case req.GetStep() == pb.CommandStep_CANCEL:
		return send(drv.Failed(c.unheld(h, a, v)))
	default:
		o, err := tagOptions(req.GetCommand().GetItem().GetOptionsJson())
		if err == nil {
			err = c.fits(a)
		}
		if err == nil {
			s, err = c.sequenceOf(req.GetCommand().GetItem(), a, o, v)
		}
		if err == nil {
			err = c.sel(ctx, s)
		}
		if err != nil {
			return send(drv.Failed(err))
		}
	}
	switch req.GetStep() {
	case pb.CommandStep_SELECT:
		return send(&pb.CommandEvent{Stage: pb.CommandStage_SELECTED, Handle: c.keep(s), DeviceHeld: s.sel})
	case pb.CommandStep_CANCEL:
		if s.sel {
			if err := c.deselect(ctx, s); err != nil {
				return send(drv.Failed(err))
			}
		}
		return send(&pb.CommandEvent{Stage: pb.CommandStage_CANCELLED})
	}
	pending, err := c.execute(ctx, s, func() error { return send(&pb.CommandEvent{Stage: pb.CommandStage_ACCEPTED}) })
	if err != nil {
		return send(drv.Failed(err))
	}
	if pending {
		return nil
	}
	return send(&pb.CommandEvent{Stage: pb.CommandStage_FINISHED})
}

// keep holds a selected command under a new handle; one held for the same point before gives way to it.
func (c *Conn) keep(s *sequence) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.selected == nil {
		c.selected = map[string]*sequence{}
	}
	for k, old := range c.selected {
		if old.a.key() == s.a.key() {
			delete(c.selected, k)
		}
	}
	c.selected[h] = s
	return h
}

// take lets the held command of the point go and returns it; nil when the handle holds none, or (sameValue) holds one
// of another value, which stays held.
func (c *Conn) take(h string, a addr, v any, sameValue bool) *sequence {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.selected[h]
	if s == nil || s.a.key() != a.key() || (sameValue && fmt.Sprint(s.value) != fmt.Sprint(v)) {
		return nil
	}
	delete(c.selected, h)
	return s
}

// unheld is why take found nothing.
func (c *Conn) unheld(h string, a addr, v any) error {
	c.mu.Lock()
	s := c.selected[h]
	c.mu.Unlock()
	if s != nil && s.a.key() == a.key() {
		return drv.Refusal(drv.CauseMismatch, "%s was selected with %v, not %v", a.key(), s.value, v)
	}
	return drv.Refusal(drv.CauseNotSelected, "%s is not selected: the selection ran out, was cancelled or ended with the link", a.key())
}
