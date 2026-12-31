// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Stepper is a Conn whose protocol carries a command in its steps: it selects a point, operates or cancels what it
// selected, and tells how an operate ends. A Conn that is not one has no selection: the host answers a SELECT with
// `device_held` false and carries out an OPERATE as a write.
//
// Step sends the step's answer, then, of an OPERATE the device took (ACCEPTED), its end (FINISHED or FAILED) when the
// device tells it before ctx ends; with no end told it returns nil after ACCEPTED. A refusal is a FAILED event, not an
// error; a non-nil error means the connection itself failed, as in Conn.Write.
type Stepper interface {
	Step(ctx context.Context, req *pb.CommandRequest, send func(*pb.CommandEvent) error) error
}

// The scheme of the causes the drivers word themselves (pb.CommandCause.Scheme), and its codes.
const (
	CauseDriver = "driver"
	// CauseNoAnswer: the request went out and nothing answered it: the device may have acted or not.
	CauseNoAnswer = "no-answer"
	// CauseMismatch: an operate or cancel of another value than the one selected.
	CauseMismatch = "mismatch"
	// CauseNotSelected: the selection named is not held here (it ran out, was cancelled, or the link was lost since).
	CauseNotSelected = "not-selected"
	// CauseShared: the device takes the point only together with what lies beside it, which may not be written.
	CauseShared = "shared"
	// CauseRefused: refused in words only.
	CauseRefused = "refused"
)

// CommandError is a refused or failed command with its cause as the protocol says it.
type CommandError struct {
	Cause *pb.CommandCause
	Err   error
}

func (e *CommandError) Error() string { return e.Err.Error() }
func (e *CommandError) Unwrap() error { return e.Err }

// Refusal is a CommandError of a driver's own cause.
func Refusal(code, format string, a ...any) error {
	err := fmt.Errorf(format, a...)
	return &CommandError{Cause: &pb.CommandCause{Scheme: CauseDriver, Code: code, Text: err.Error()}, Err: err}
}

// Shared refuses to write a point the device takes only together with what lies beside it.
func Shared(address string) error {
	return Refusal(CauseShared, "%s is written only together with what lies beside it", address)
}

// CauseOf is why err refused a command: its CommandError's cause, or nil when it carries none.
func CauseOf(err error) *pb.CommandCause {
	var ce *CommandError
	if errors.As(err, &ce) {
		return ce.Cause
	}
	return nil
}

// Failed is the FAILED event of err: its cause, or its words as the drivers' own.
func Failed(err error) *pb.CommandEvent {
	c := CauseOf(err)
	if c == nil {
		c = &pb.CommandCause{Scheme: CauseDriver, Code: CauseRefused, Text: err.Error()}
	}
	return &pb.CommandEvent{Stage: pb.CommandStage_FAILED, Cause: c}
}

type optionsKey struct{}

// WithOptions is ctx carrying how the commands of a write are sent.
func WithOptions(ctx context.Context, o *pb.CommandOptions) context.Context {
	if o == nil {
		return ctx
	}
	return context.WithValue(ctx, optionsKey{}, o)
}

// OptionsOf is how the commands of the write running in ctx are sent; empty, never nil, when the write does not say.
func OptionsOf(ctx context.Context) *pb.CommandOptions {
	if o, ok := ctx.Value(optionsKey{}).(*pb.CommandOptions); ok {
		return o
	}
	return &pb.CommandOptions{}
}

// Follow is how long the end of a command is waited for: what the options say, else d.
func Follow(o *pb.CommandOptions, d time.Duration) time.Duration {
	if ms := o.GetFollowMs(); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return d
}

// Chosen is a yes or no of the options, else def.
func Chosen(c pb.Choice, def bool) bool {
	switch c {
	case pb.Choice_YES:
		return true
	case pb.Choice_NO:
		return false
	}
	return def
}

// stepAnswer bounds a step's own answer, beyond the time an operate's end is followed.
const stepAnswer = 10 * time.Second

// maxFollow is the longest an operate's end is followed.
const maxFollow = time.Hour

// Command runs one step of a command and streams what comes of it.
func (h *Host) Command(req *pb.CommandRequest, stream SendStream[pb.CommandEvent]) error {
	l, err := h.link(req.GetConnectionId())
	if err != nil {
		return err
	}
	if req.GetCommand().GetItem() == nil {
		return hostError(InvalidArgument, "a command names its point")
	}
	if s := req.GetStep(); s != pb.CommandStep_SELECT && s != pb.CommandStep_OPERATE && s != pb.CommandStep_CANCEL {
		return hostError(InvalidArgument, fmt.Sprintf("no step %q of a command", s))
	}
	if req.Options == nil {
		req.Options = &pb.CommandOptions{}
	}
	d := stepAnswer
	if req.GetStep() == pb.CommandStep_OPERATE {
		d += min(Follow(req.GetOptions(), 0), maxFollow)
	}
	ctx, cancel := context.WithTimeout(stream.Context(), d)
	defer cancel()
	if err := l.step(ctx, req, stream.Send); err != nil {
		return hostError(Unavailable, err.Error())
	}
	return nil
}

func (l *link) step(ctx context.Context, req *pb.CommandRequest, send func(*pb.CommandEvent) error) (err error) {
	id := l.spec.GetConnectionId()
	c, _ := l.current()
	if c == nil {
		return fmt.Errorf("%s is not connected", id)
	}
	leave := l.underWay.enter()
	asked, over := context.WithTimeout(ctx, stepAnswer) // the end is followed for longer
	defer over()
	got := silent
	defer func() {
		if err != nil {
			got = silent
		}
		l.underWay.end(asked, got, err, leave)
	}()
	ctx = WithOptions(withConnection(ctx, id), req.GetOptions())
	Trace(id, "", nil, fmt.Sprintf("%s %s", req.GetStep(), req.GetCommand().GetItem().GetAddress()))
	told := send
	send = func(e *pb.CommandEvent) error {
		Trace(id, "", nil, fmt.Sprintf("%s %s: %s", req.GetStep(), req.GetCommand().GetItem().GetAddress(), said(e)))
		switch e.GetStage() {
		case pb.CommandStage_ACCEPTED:
			leave() // what follows is only heard
			got = plain
		case pb.CommandStage_SELECTED, pb.CommandStage_FINISHED, pb.CommandStage_CANCELLED:
			got = plain
		case pb.CommandStage_FAILED:
			got = answerOf([]*pb.WriteStatus{{Cause: e.GetCause()}}, nil)
		}
		return told(e)
	}
	if s, ok := c.(Stepper); ok && !IsBit(req.GetCommand().GetItem()) {
		err = s.Step(ctx, req, send)
	} else {
		err = PlainStep(req, send, func(items []*pb.WriteItem) ([]*pb.WriteStatus, error) { return l.writeAll(ctx, items) })
	}
	if err != nil {
		say(slog.LevelWarn, id, "command failed", "step", req.GetStep().String(), "error", err.Error())
		if ctx.Err() == nil { // a caller that went away is no failure of the link
			l.fail(err)
		}
	}
	return err
}

func said(e *pb.CommandEvent) string {
	if c := e.GetCause(); c != nil {
		return fmt.Sprintf("%s (%s %s: %s)", e.GetStage(), c.GetScheme(), c.GetCode(), c.GetText())
	}
	return e.GetStage().String()
}

// PlainStep is a step on a point with no selection of its own: nothing is sent before the operate, which is a write.
func PlainStep(req *pb.CommandRequest, send func(*pb.CommandEvent) error, write func([]*pb.WriteItem) ([]*pb.WriteStatus, error)) error {
	switch req.GetStep() {
	case pb.CommandStep_SELECT:
		return send(&pb.CommandEvent{Stage: pb.CommandStage_SELECTED})
	case pb.CommandStep_CANCEL:
		return send(&pb.CommandEvent{Stage: pb.CommandStage_CANCELLED})
	}
	res, err := write([]*pb.WriteItem{req.GetCommand()})
	if err != nil {
		return err
	}
	return send(Outcome(res))
}

// Outcome is what an operate carried out as a write came to: ACCEPTED (a write that is taken says nothing of the end of
// what it moves), or FAILED.
func Outcome(res []*pb.WriteStatus) *pb.CommandEvent {
	if len(res) != 1 || res[0] == nil {
		return Failed(Refusal(CauseNoAnswer, "no answer"))
	}
	st := res[0]
	switch {
	case st.GetOk():
		return &pb.CommandEvent{Stage: pb.CommandStage_ACCEPTED}
	case st.GetCause() != nil:
		return &pb.CommandEvent{Stage: pb.CommandStage_FAILED, Cause: st.GetCause()}
	}
	return Failed(errors.New(st.GetError()))
}
