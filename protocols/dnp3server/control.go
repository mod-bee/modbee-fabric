// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/server"
)

// restartDelay is what the outstation tells a master that restarted it: poll again after this.
const restartDelay = 500 * time.Millisecond

// handler is one outstation's go-dnp3 Handler: a master's controls and writes, restarts and time synchronization.
type handler struct {
	s  *Server
	st *station
}

// resolve is the write a control asks for: its point, the tag's value, and whether there is anything to write (a CROB
// with count 0 changes nothing) — or the status that refuses it. A point the map does not let masters command, and
// an operation with no value of the tag's (NUL, a queued or cleared CROB), are NOT_SUPPORTED.
func (h *handler) resolve(c server.Command) (*served, any, bool, app.CommandStatus) {
	switch v := c.Value.(type) {
	case app.CROB:
		p := h.s.point(h.st, server.BinaryOutput, c.Index)
		if p == nil || !p.Writable || v.Queue || v.Clear {
			return nil, nil, false, app.StatusNotSupported
		}
		on, ok := crobState(v)
		if !ok {
			return nil, nil, false, app.StatusNotSupported
		}
		return p, on, v.Count > 0, app.StatusSuccess
	case app.AnalogOutput:
		p := h.s.point(h.st, server.AnalogOutput, c.Index)
		if p == nil || !p.Writable {
			return nil, nil, false, app.StatusNotSupported
		}
		if math.IsNaN(v.Value) || math.IsInf(v.Value, 0) {
			return nil, nil, false, app.StatusOutOfRange
		}
		if p.DataType == "int" {
			return p, math.Round(v.Value), true, app.StatusSuccess
		}
		return p, v.Value, true, app.StatusSuccess
	}
	return nil, nil, false, app.StatusNotSupported
}

// crobState is the state a CROB asks a binary output for: a close (or a latch or pulse on) is true, a trip (or a
// latch or pulse off) false.
func crobState(c app.CROB) (bool, bool) {
	switch c.TripClose {
	case app.TCCClose:
		return true, true
	case app.TCCTrip:
		return false, true
	}
	switch c.Op {
	case app.OpLatchOn, app.OpPulseOn:
		return true, true
	case app.OpLatchOff, app.OpPulseOff:
		return false, true
	}
	return false, false
}

// Select checks a control without executing it.
func (h *handler) Select(_ context.Context, c server.Command) app.CommandStatus {
	_, _, _, status := h.resolve(c)
	return status
}

// Operate executes a control through core's write path; the output's status is then the device's read-back.
func (h *handler) Operate(ctx context.Context, c server.Command, _ server.OperateType) app.CommandStatus {
	p, v, write, status := h.resolve(c)
	if status != app.StatusSuccess || !write {
		h.s.stats.command(status == app.StatusSuccess)
		return status
	}
	if err := h.write(ctx, p, v, fmt.Sprint(c.Master)); err != nil {
		var refused *refusal
		if errors.As(err, &refused) {
			return refused.status
		}
		return app.StatusHardwareError
	}
	return app.StatusSuccess
}

// refusal is core's refusal of a write, with the status the master gets.
type refusal struct {
	status app.CommandStatus
	err    error
}

func (r *refusal) Error() string { return r.err.Error() }

// write writes a master's value through core (who: the master, as the audit names it) and keeps the read-back as
// the point's value.
func (h *handler) write(ctx context.Context, p *served, v any, who string) error {
	back, status, err := h.s.w.Write(ctx, p.TagID, v, who)
	h.s.stats.command(err == nil)
	if err != nil {
		h.s.Fail("the write of %s by master %s was refused: %v", p.Path, who, err)
		if status == 0 {
			status = app.StatusHardwareError
		}
		return &refusal{status: status, err: err}
	}
	nv := northbound.Value{ID: p.TagID, V: v, Q: qualityGood, T: time.Now().UnixMilli()}
	if back != nil {
		nv.V, nv.Q = back.V, back.Q
	}
	h.s.SetValues([]northbound.Value{nv})
	return nil
}

// WriteOctetString is a master's WRITE of an octet string: through core's write path, as the tag's text.
func (h *handler) WriteOctetString(ctx context.Context, index uint32, data []byte) error {
	p := h.s.point(h.st, server.OctetString, index)
	if p == nil || !p.Writable {
		h.s.stats.command(false)
		return fmt.Errorf("octet string %d is not written by a master", index)
	}
	return h.write(ctx, p, string(data), fmt.Sprintf("of outstation %d", h.st.addr))
}

// WriteAttribute refuses a master's WRITE of a device attribute: the gateway's name and identity are set on the
// gateway.
func (h *handler) WriteAttribute(context.Context, uint8, app.Attribute) error {
	return errors.New("the gateway's device attributes are set on the gateway")
}

// Restart is a master's COLD_RESTART or WARM_RESTART: the outstation starts over as after a restart (DEVICE_RESTART,
// its event buffers emptied, unsolicited responses from the null one); the gateway itself goes on.
func (h *handler) Restart(_ context.Context, cold bool) (time.Duration, error) {
	kind := "warm"
	if cold {
		kind = "cold"
	}
	h.s.logf("outstation %d: %s restart asked by a master", h.st.addr, kind)
	srv := h.st.srv
	time.AfterFunc(restartDelay/5, srv.Restart)
	return restartDelay, nil
}

// SetTime is a master's time synchronization: the outstation's clock (go-dnp3's) is set; the gateway's own is not.
func (h *handler) SetTime(_ context.Context, t time.Time) {
	h.s.stats.synced(t)
}
