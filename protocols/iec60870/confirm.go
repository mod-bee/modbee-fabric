// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"log/slog"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// strayFor: how long an answer that did not come in time is still looked out for. Until then nothing more is sent to
// that address: the late answer could be taken for the next command's.
const strayFor = 30 * time.Second

// asked is a command at the station, by its object: the answer it waits for, or none any more (stray).
type asked struct {
	req   *asdu.ASDU
	got   chan *asdu.ASDU
	stray time.Time
}

// confirm sends a command object as an activation (a select, an execute) or a deactivation and waits for the station's
// answer to it. One without an answer, or with one that does not fit, is not known; the connection and every other
// point of it stand.
func (c *Conn) confirm(ctx context.Context, step string, s *sequence, cause asdu.Cause, o asdu.InformationObject) error {
	req := asdu.New(cause, s.a.ca, o)
	req.Originator = c.opt.Originator
	x := &asked{req: req, got: make(chan *asdu.ASDU, 1)}
	key := pointKey(s.a.ca, o.Address())
	c.mu.Lock()
	if had := c.asked[key]; had != nil && (had.stray.IsZero() || time.Now().Before(had.stray)) {
		c.mu.Unlock()
		return drv.Refusal(drv.CauseRefused, "nothing was sent to %s: the station has not answered an earlier command to it", s.a.key())
	}
	if c.asked == nil {
		c.asked = map[string]*asked{}
	}
	c.asked[key] = x
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	if err := c.st.Send(ctx, req); err != nil {
		c.letGo(key, x, false)
		return answered(step, s, err)
	}
	var a *asdu.ASDU
	select {
	case a = <-x.got:
	case <-ctx.Done():
	case <-c.done:
	}
	if a == nil {
		c.letGo(key, x, true)
		return drv.Refusal(drv.CauseNoAnswer, "the station did not answer the %s of %s", step, s.a.key())
	}
	known, err := c.judged(step, s, cause, a)
	c.letGo(key, x, !known)
	return err
}

// judged is what the station's answer says of the command: whether that settles it, and why it is not confirmed.
func (c *Conn) judged(step string, s *sequence, cause asdu.Cause, a *asdu.ASDU) (known bool, err error) {
	switch {
	case a.Negative || a.Cause.IsUnknown() || a.Cause == asdu.CauseNotAuthorized:
		return true, negative(a)
	case a.Cause == asdu.CauseActivationCon && cause == asdu.CauseActivation, a.Cause == asdu.CauseDeactivationCon && cause == asdu.CauseDeactivation:
		return true, nil
	case a.Cause == asdu.CauseActivationCon:
		c.said.Do(func() {
			slog.Warn("the station confirms a cancelled select with the cause of an activation (7) in place of a deactivation's (9): taken as confirmed", "point", s.a.key())
		})
		return true, nil
	}
	return false, drv.Refusal(drv.CauseNoAnswer, "the station answered the %s of %s with the cause %s, so it is not known whether it took it", step, s.a.key(), a.Cause)
}

// letGo ends the wait for a command's answer; owed: the answer may still come.
func (c *Conn) letGo(key string, x *asked, owed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if owed {
		x.stray = time.Now().Add(strayFor)
	} else if c.asked[key] == x {
		delete(c.asked, key)
	}
}

// answers gives the command it belongs to what the station said of a command object: any cause but the end of an
// activation, which comes after the answer.
func (c *Conn) answers(a *asdu.ASDU) {
	if a.Cause == asdu.CauseActivationTerm && !a.Negative || !a.Type.IsProcessCommand() || len(a.Objects) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ca := range []asdu.CommonAddr{a.CommonAddr, asdu.Broadcast, c.broadcast()} {
		key := pointKey(ca, a.Objects[0].Address())
		x := c.asked[key]
		if x == nil || x.req.Type != a.Type || !sameCommand(a.Objects[0], x.req.Objects[0]) {
			continue
		}
		if !x.stray.IsZero() {
			delete(c.asked, key)
			return
		}
		select {
		case x.got <- a:
		default:
		}
		return
	}
}

// sameCommand: an answer carries back what was commanded, and whether it was a select.
func sameCommand(m, r asdu.InformationObject) bool {
	switch r := r.(type) {
	case asdu.SingleCommand:
		m, ok := m.(asdu.SingleCommand)
		return ok && m.Value == r.Value && m.Select == r.Select
	case asdu.DoubleCommand:
		m, ok := m.(asdu.DoubleCommand)
		return ok && m.Value == r.Value && m.Select == r.Select
	case asdu.StepCommand:
		m, ok := m.(asdu.StepCommand)
		return ok && m.Value == r.Value && m.Select == r.Select
	case asdu.SetpointNormalized:
		m, ok := m.(asdu.SetpointNormalized)
		return ok && m.Select == r.Select
	case asdu.SetpointScaled:
		m, ok := m.(asdu.SetpointScaled)
		return ok && m.Select == r.Select
	case asdu.SetpointFloat:
		m, ok := m.(asdu.SetpointFloat)
		return ok && m.Select == r.Select
	case asdu.BitstringCommand:
		m, ok := m.(asdu.BitstringCommand)
		return ok && m.Value == r.Value
	}
	return false
}
