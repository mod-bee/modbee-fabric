// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"
	"github.com/otfabric/go-dnp3/link"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// classesOf: a written class (1–3), or every event class for true.
func classesOf(v any) ([]int, error) {
	if b, ok := v.(bool); ok {
		if !b {
			return nil, errors.New("write true, or a class 1 to 3")
		}
		return []int{1, 2, 3}, nil
	}
	f, err := number(v)
	if err != nil || f < 1 || f > 3 || f != float64(int(f)) {
		return nil, fmt.Errorf("%v is not an event class (1 to 3)", v)
	}
	return []int{int(f)}, nil
}

// timeOf: a written time, as ISO text or milliseconds since 1970.
func timeOf(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(x))
		if err != nil {
			return time.Time{}, errors.New("a time is ISO text (2026-10-27T10:00:00Z) or milliseconds since 1970")
		}
		return t, nil
	case int64:
		return time.UnixMilli(x), nil
	case uint64:
		return time.UnixMilli(int64(x)), nil
	case float64:
		return time.UnixMilli(int64(x)), nil
	}
	return time.Time{}, errors.New("a time is ISO text (2026-10-27T10:00:00Z) or milliseconds since 1970")
}

// targetHeader: the points an operation applies to — all of a type, or one.
func targetHeader(a address) app.Header {
	return pointsHeader(kinds[a.long].group, a)
}

func pointsHeader(g uint8, a address) app.Header {
	if a.hasIndex {
		return app.IndexRange(app.GV(g, 0), a.index, a.index)
	}
	return app.AllObjects(app.GV(g, 0))
}

// frozenOf: where a freeze of a type puts its values.
var frozenOf = map[string]string{"counter": "frozen-counter", "analog-input": "frozen-analog-input"}

var freezes = map[string]struct {
	clear, noAck bool
	fc           app.FunctionCode
}{
	"freeze": {false, false, app.FuncImmediateFreeze}, "freeze-clear": {true, false, app.FuncFreezeClear},
	"freeze-no-ack": {false, true, app.FuncImmediateFreezeNoAck}, "freeze-clear-no-ack": {true, true, app.FuncFreezeClearNoAck},
}

var applications = map[string]app.FunctionCode{"start-application": app.FuncStartApplication,
	"stop-application": app.FuncStopApplication, "initialize-application": app.FuncInitializeApplication}

// run executes an operation and returns its outcome, which the operation's point reads back.
func (c *conn) run(ctx context.Context, a address, v any, o tagOptions, w pb.WireType) (any, error) {
	dest, broadcast := broadcasts[o.Broadcast]
	cast := func(fc app.FunctionCode, hs ...app.Header) error {
		return c.m.Broadcast(ctx, link.Address(dest), fc, hs...)
	}
	if broadcast && !castable[a.op] {
		return nil, fmt.Errorf("%s cannot be broadcast (it needs the outstation's answer)", a.op)
	}
	switch a.op {
	case "integrity-poll":
		_, err := c.m.IntegrityPoll(ctx)
		return true, err
	case "event-poll":
		classes, err := classesOf(v)
		if err != nil {
			return nil, err
		}
		_, err = c.m.EventPoll(ctx, classes...)
		return v, err
	case "time-sync":
		return c.syncTime(ctx, v, broadcast, cast)
	case "cold-restart", "warm-restart":
		if broadcast {
			fc := map[string]app.FunctionCode{"cold-restart": app.FuncColdRestart, "warm-restart": app.FuncWarmRestart}[a.op]
			return true, cast(fc)
		}
		restart := c.m.ColdRestart
		if a.op == "warm-restart" {
			restart = c.m.WarmRestart
		}
		d, err := restart(ctx)
		if w == pb.WireType_UINT32 {
			return uint32(d.Milliseconds()), err
		}
		return true, err
	case "clear-restart":
		return true, c.m.ClearRestart(ctx)
	case "enable-unsolicited", "disable-unsolicited":
		classes, err := classesOf(v)
		if err != nil {
			return nil, err
		}
		if broadcast {
			fc := map[string]app.FunctionCode{"enable-unsolicited": app.FuncEnableUnsolicited, "disable-unsolicited": app.FuncDisableUnsolicited}[a.op]
			return v, cast(fc, app.ClassHeaders(classes...)...)
		}
		if a.op == "enable-unsolicited" {
			return v, c.m.EnableUnsolicited(ctx, classes...)
		}
		return v, c.m.DisableUnsolicited(ctx, classes...)
	case "save-config":
		_, err := c.m.Request(ctx, app.FuncSaveConfiguration)
		return true, err
	case "initialize-data":
		_, err := c.m.Request(ctx, app.FuncInitializeData)
		return true, err
	case "start-application", "stop-application", "initialize-application":
		name, ok := v.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, errors.New("write the application's name")
		}
		_, err := c.m.Request(ctx, applications[a.op], app.FreeFormat(app.G90V1, app.Raw{Data: []byte(name)}))
		return name, err
	case "activate-config":
		return c.activate(ctx, v)
	case "freeze-at-time":
		return c.freezeAt(ctx, a, v)
	case "assign-class":
		f, err := number(v)
		if err != nil || f < 0 || f > 3 || f != float64(int(f)) {
			return nil, fmt.Errorf("%v is not a class (0 to 3)", v)
		}
		if err := c.m.AssignClass(ctx, int(f), targetHeader(a)); err != nil {
			return nil, err
		}
		// Events of all three classes read together after an assignment keep the order they were made in.
		_, err = c.m.EventPoll(ctx)
		return v, err
	}
	fz, ok := freezes[a.op]
	if !ok {
		return nil, fmt.Errorf("%s is not an operation", a.op)
	}
	if broadcast {
		return true, cast(fz.fc, targetHeader(a))
	}
	if err := c.m.Freeze(ctx, fz.clear, fz.noAck, targetHeader(a)); err != nil {
		return nil, err
	}
	// The frozen values read at once: a freeze is made to be read.
	if fz.noAck {
		time.Sleep(100 * time.Millisecond) // nothing answers: give the outstation its moment
	}
	res, err := c.m.Read(ctx, pointsHeader(kinds[frozenOf[a.long]].group, a))
	c.settle(res)
	return true, err
}

// castable: the operations the outstation carries out without answering, which a broadcast can send.
var castable = map[string]bool{"time-sync": true, "cold-restart": true, "warm-restart": true, "enable-unsolicited": true,
	"disable-unsolicited": true, "freeze": true, "freeze-clear": true, "freeze-no-ack": true, "freeze-clear-no-ack": true}

// syncTime: true runs the connection's procedure (LAN or non-LAN), "lan" or "non-lan" that one, a time writes it.
func (c *conn) syncTime(ctx context.Context, v any, broadcast bool, cast func(app.FunctionCode, ...app.Header) error) (any, error) {
	if s, ok := v.(string); ok && (s == "lan" || s == "non-lan") {
		p := client.TimeSyncLAN
		if s == "non-lan" {
			p = client.TimeSyncNonLAN
		}
		return s, c.m.SyncTime(ctx, p)
	}
	if b, ok := v.(bool); ok {
		if !b {
			return nil, errors.New("write true, lan, non-lan or a time")
		}
		if broadcast {
			return true, cast(app.FuncWrite, app.Counted(app.G50V1, app.AbsoluteTime{Time: app.Now()}))
		}
		return true, c.m.SyncTime(ctx, c.procedure())
	}
	t, err := timeOf(v)
	if err != nil {
		return nil, err
	}
	if broadcast {
		return v, cast(app.FuncWrite, app.Counted(app.G50V1, app.AbsoluteTime{Time: app.TimestampOf(t)}))
	}
	return v, c.m.WriteTime(ctx, t)
}

// procedure: the connection's time synchronisation procedure; by default LAN on a network, non-LAN on a serial line.
func (c *conn) procedure() client.TimeSync {
	switch c.cfg.TimeSync {
	case "lan":
		return client.TimeSyncLAN
	case "non-lan":
		return client.TimeSyncNonLAN
	}
	if c.cfg.Transport == "serial" {
		return client.TimeSyncNonLAN
	}
	return client.TimeSyncLAN
}

// activate: ACTIVATE_CONFIG of a file (its name) or several (a JSON list of names); the outstation's status of each.
func (c *conn) activate(ctx context.Context, v any) (any, error) {
	var names []string
	switch x := v.(type) {
	case string:
		names = []string{x}
	case []any:
		for _, n := range x {
			s, ok := n.(string)
			if !ok {
				return nil, errors.New("a configuration is a file name")
			}
			names = append(names, s)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("write the configuration file's name, or a list of them")
	}
	specs := make([]app.Value, len(names))
	for i, n := range names {
		specs[i] = app.FileSpecification{Name: n}
	}
	statuses, err := c.m.ActivateConfig(ctx, app.FreeFormat(app.G70V8, specs...))
	if err != nil {
		return nil, err
	}
	for _, s := range statuses {
		for _, r := range s.Results {
			if r.Code != 0 {
				return nil, fmt.Errorf("the outstation did not activate it: status %d %s", r.Code, r.Text)
			}
		}
	}
	if len(names) == 1 {
		return names[0], nil
	}
	return v, nil
}

// freezeAt: a freeze at a time (ISO text, milliseconds, or {"at": …, "intervalMs": n} to repeat it).
func (c *conn) freezeAt(ctx context.Context, a address, v any) (any, error) {
	var at time.Time
	var every time.Duration
	var err error
	if m, ok := v.(map[string]any); ok {
		if at, err = timeOf(m["at"]); err != nil {
			return nil, err
		}
		if n, ok := m["intervalMs"]; ok {
			f, err := number(n)
			if err != nil || f < 0 {
				return nil, errors.New("intervalMs is a number of milliseconds")
			}
			every = time.Duration(f) * time.Millisecond
		}
	} else if at, err = timeOf(v); err != nil {
		return nil, err
	}
	return v, c.m.FreezeAtTime(ctx, at, every, targetHeader(a))
}
