// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/telecontrol"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The commands a write to a point can send.
const (
	cmdSingle     = "single"              // C_SC_NA_1 / C_SC_TA_1
	cmdDouble     = "double"              // C_DC_NA_1 / C_DC_TA_1
	cmdStep       = "step"                // C_RC_NA_1 / C_RC_TA_1
	cmdNormalized = "setpoint-normalized" // C_SE_NA_1 / C_SE_TA_1
	cmdScaled     = "setpoint-scaled"     // C_SE_NB_1 / C_SE_TB_1
	cmdFloat      = "setpoint-float"      // C_SE_NC_1 / C_SE_TC_1
	cmdBitstring  = "bitstring"           // C_BO_NA_1 / C_BO_TA_1

	// Parameters of the point's measured value (P_ME_NA_1, P_ME_NB_1 or P_ME_NC_1, as the point is reported), and
	// the activation of parameters (P_AC_NA_1).
	cmdThreshold  = "parameter-threshold"
	cmdSmoothing  = "parameter-smoothing"
	cmdLowLimit   = "parameter-low-limit"
	cmdHighLimit  = "parameter-high-limit"
	cmdActivation = "parameter-activation"
)

// parameterKind is a parameter command's kind of parameter (KPA).
var parameterKind = map[string]uint8{cmdThreshold: asdu.ParameterThreshold, cmdSmoothing: asdu.ParameterSmoothing,
	cmdLowLimit: asdu.ParameterLowLimit, cmdHighLimit: asdu.ParameterHighLimit}

// opts are a point's own options (the manifest's tag options): how a write to it commands the station.
type opts struct {
	command        string   // a cmd*; empty: the command of the point's reported type, else of its wire type
	commandAddress asdu.IOA // where the command goes; 0: the point's own address
	sel            *bool    // select before operate; nil: as the connection
	timeTag        *bool    // with a time tag; nil: as the connection
	qualifier      uint8    // QU of a single, double or step command (0 to 31), QL of a set point (0 to 127)
	counterGroup   int      // a counter interrogation's group (1 to 4); 0: the general request
}

// number is a JSON option's number; blank (absent, null or "") is ok=false.
func number(m map[string]any, k string) (n float64, ok bool, err error) {
	switch v := m[k].(type) {
	case nil:
		return 0, false, nil
	case float64:
		return v, true, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return 0, false, nil
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false, fmt.Errorf("%s: %q is not a number", k, v)
		}
		return f, true, nil
	}
	return 0, false, fmt.Errorf("%s: %v is not a number", k, m[k])
}

// choice is a yes/no option that may defer to the connection ("connection" or blank: nil).
func choice(m map[string]any, k string) (*bool, error) {
	switch v := m[k].(type) {
	case nil:
		return nil, nil
	case bool:
		return &v, nil
	case string:
		switch v {
		case "", "connection":
			return nil, nil
		case "yes":
			t := true
			return &t, nil
		case "no":
			f := false
			return &f, nil
		}
	}
	return nil, fmt.Errorf("%s: %v is not yes, no or connection", k, m[k])
}

// tagOptions reads a point's options.
func tagOptions(raw string) (opts, error) {
	var o opts
	if strings.TrimSpace(raw) == "" {
		return o, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return o, fmt.Errorf("the point's options: %w", err)
	}
	switch c, _ := m["command"].(string); c {
	case "", cmdSingle, cmdDouble, cmdStep, cmdNormalized, cmdScaled, cmdFloat, cmdBitstring,
		cmdThreshold, cmdSmoothing, cmdLowLimit, cmdHighLimit, cmdActivation:
		o.command = c
	default:
		return o, fmt.Errorf("no command %q (single, double, step, setpoint-normalized, setpoint-scaled, setpoint-float, bitstring, "+
			"parameter-threshold, parameter-smoothing, parameter-low-limit, parameter-high-limit or parameter-activation)", c)
	}
	if n, ok, err := number(m, "commandAddress"); err != nil {
		return o, err
	} else if ok {
		if n < 1 || n > 16777215 || n != math.Trunc(n) {
			return o, errors.New("a command's object address is 1 to 16777215")
		}
		o.commandAddress = asdu.IOA(n)
	}
	var err error
	if o.sel, err = choice(m, "select"); err != nil {
		return o, err
	}
	if o.timeTag, err = choice(m, "timeTag"); err != nil {
		return o, err
	}
	if n, ok, err := number(m, "qualifier"); err != nil {
		return o, err
	} else if ok {
		if n < 0 || n > 127 || n != math.Trunc(n) {
			return o, errors.New("a command's qualifier is 0 to 31 (a set point's 0 to 127)")
		}
		o.qualifier = uint8(n)
	}
	if n, ok, err := number(m, "counterGroup"); err != nil {
		return o, err
	} else if ok {
		if _, err := counterRequest(int(n)); err != nil {
			return o, err
		}
		o.counterGroup = int(n)
	}
	return o, nil
}

// numeric is a written value as a number.
func numeric(v any) (float64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case int64:
		return float64(x), nil
	case uint64:
		return float64(x), nil
	case float64:
		return x, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err == nil {
			return f, nil
		}
	}
	return 0, fmt.Errorf("%v is not a number", v)
}

// commandOf is the command a point's write sends when its options name none: the one that answers the type the
// station reports the point as, else the one its wire type suggests.
func commandOf(t asdu.TypeID, w pb.WireType) (string, error) {
	switch t {
	case asdu.M_SP_NA_1, asdu.M_SP_TA_1, asdu.M_SP_TB_1:
		return cmdSingle, nil
	case asdu.M_DP_NA_1, asdu.M_DP_TA_1, asdu.M_DP_TB_1:
		return cmdDouble, nil
	case asdu.M_ST_NA_1, asdu.M_ST_TA_1, asdu.M_ST_TB_1:
		return cmdStep, nil
	case asdu.M_ME_NA_1, asdu.M_ME_TA_1, asdu.M_ME_TD_1, asdu.M_ME_ND_1:
		return cmdNormalized, nil
	case asdu.M_ME_NB_1, asdu.M_ME_TB_1, asdu.M_ME_TE_1:
		return cmdScaled, nil
	case asdu.M_ME_NC_1, asdu.M_ME_TC_1, asdu.M_ME_TF_1:
		return cmdFloat, nil
	case asdu.M_BO_NA_1, asdu.M_BO_TA_1, asdu.M_BO_TB_1:
		return cmdBitstring, nil
	}
	switch w {
	case pb.WireType_BOOL:
		return cmdSingle, nil
	case pb.WireType_INT16:
		return cmdScaled, nil
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return cmdFloat, nil
	case pb.WireType_UINT32:
		return cmdBitstring, nil
	}
	return "", errors.New("the station has not reported this point: choose the command in the point's options")
}

// build makes the command (select or execute) of a written value; the time tag, when asked, is the moment it is sent.
func build(command string, ioa asdu.IOA, v any, q uint8) (func(sel bool, at time.Time) asdu.InformationObject, error) {
	ts := func(at time.Time) asdu.Timestamp { return asdu.Timestamp{Time: at} }
	cq := asdu.CommandQualifier(q)
	if command != cmdNormalized && command != cmdScaled && command != cmdFloat && command != cmdBitstring && q > 31 {
		return nil, errors.New("a command's qualifier is 0 to 31")
	}
	switch command {
	case cmdSingle:
		on, err := drv.Truthy(v)
		if err != nil {
			return nil, err
		}
		return func(sel bool, at time.Time) asdu.InformationObject {
			return asdu.SingleCommand{IOA: ioa, Value: on, Qualifier: cq, Select: sel, Time: ts(at)}
		}, nil
	case cmdDouble, cmdStep:
		// A bit is the state it names (ON or higher, OFF or lower); a number is the standard's code, 1 or 2.
		code := asdu.DoubleState(0)
		if b, ok := v.(bool); ok {
			code = asdu.DoubleOff
			if b {
				code = asdu.DoubleOn
			}
		} else if n, err := numeric(v); err == nil && (n == 1 || n == 2) {
			code = asdu.DoubleState(n)
		} else {
			return nil, fmt.Errorf("a %s command is 1 (%s) or 2 (%s), not %v", command,
				map[bool]string{true: "OFF", false: "lower"}[command == cmdDouble], map[bool]string{true: "ON", false: "higher"}[command == cmdDouble], v)
		}
		if command == cmdDouble {
			return func(sel bool, at time.Time) asdu.InformationObject {
				return asdu.DoubleCommand{IOA: ioa, Value: code, Qualifier: cq, Select: sel, Time: ts(at)}
			}, nil
		}
		return func(sel bool, at time.Time) asdu.InformationObject {
			return asdu.StepCommand{IOA: ioa, Value: asdu.StepDirection(code), Qualifier: cq, Select: sel, Time: ts(at)}
		}, nil
	}
	n, err := numeric(v)
	if err != nil {
		return nil, err
	}
	switch command {
	case cmdNormalized:
		if n < -1 || n > 1 {
			return nil, fmt.Errorf("a normalized set point is -1 to 1, not %v", n)
		}
		return func(sel bool, at time.Time) asdu.InformationObject {
			return asdu.SetpointNormalized{IOA: ioa, Value: asdu.NormalizedFromFloat(n), Qualifier: q, Select: sel, Time: ts(at)}
		}, nil
	case cmdScaled:
		if n < math.MinInt16 || n > math.MaxInt16 || n != math.Trunc(n) {
			return nil, fmt.Errorf("a scaled set point is a whole number -32768 to 32767, not %v", n)
		}
		return func(sel bool, at time.Time) asdu.InformationObject {
			return asdu.SetpointScaled{IOA: ioa, Value: int16(n), Qualifier: q, Select: sel, Time: ts(at)}
		}, nil
	case cmdFloat:
		return func(sel bool, at time.Time) asdu.InformationObject {
			return asdu.SetpointFloat{IOA: ioa, Value: float32(n), Qualifier: q, Select: sel, Time: ts(at)}
		}, nil
	case cmdBitstring:
		if n < 0 || n > math.MaxUint32 || n != math.Trunc(n) {
			return nil, fmt.Errorf("a bitstring is a whole number 0 to 4294967295, not %v", n)
		}
		return func(_ bool, at time.Time) asdu.InformationObject {
			return asdu.BitstringCommand{IOA: ioa, Value: uint32(n), Time: ts(at)}
		}, nil
	}
	return nil, fmt.Errorf("no command %q", command)
}

// parameter makes a parameter of the point's measured value, in the point's format (the type the station reports it
// as, else its wire type), or a parameter activation whose value is its qualifier (QPA).
func parameter(command string, ioa asdu.IOA, t asdu.TypeID, w pb.WireType, v any) (asdu.InformationObject, error) {
	n, err := numeric(v)
	if err != nil {
		return nil, err
	}
	if command == cmdActivation {
		if _, isBit := v.(bool); isBit {
			n = float64(asdu.ActivateObjectParameter)
		}
		if n < 1 || n > 3 || n != math.Trunc(n) {
			return nil, fmt.Errorf("a parameter activation is 1 (loaded parameters), 2 (this point's) or 3 (cyclic transmission), not %v", v)
		}
		return asdu.ParameterActivation{IOA: ioa, Qualifier: uint8(n)}, nil
	}
	kind := parameterKind[command]
	format, err := commandOf(t, w)
	if err != nil || (format != cmdNormalized && format != cmdScaled && format != cmdFloat) {
		return nil, errors.New("a parameter belongs to a measured Value: the station has not reported this point as one, and its wire type does not say which")
	}
	switch format {
	case cmdNormalized:
		if n < -1 || n > 1 {
			return nil, fmt.Errorf("a normalized parameter is -1 to 1, not %v", n)
		}
		return asdu.ParameterNormalized{IOA: ioa, Value: asdu.NormalizedFromFloat(n), Qualifier: kind}, nil
	case cmdScaled:
		if n < math.MinInt16 || n > math.MaxInt16 || n != math.Trunc(n) {
			return nil, fmt.Errorf("a scaled parameter is a whole number -32768 to 32767, not %v", n)
		}
		return asdu.ParameterScaled{IOA: ioa, Value: int16(n), Qualifier: kind}, nil
	}
	return asdu.ParameterFloat{IOA: ioa, Value: float32(n), Qualifier: kind}, nil
}

// refused says what a station's refusal means.
func refused(err error) error {
	var neg *iec104.NegativeError // IEC 104's client
	if errors.As(err, &neg) && neg.ASDU != nil {
		return fmt.Errorf("the station refused it (%s, %s)", neg.ASDU.Type, neg.ASDU.Cause)
	}
	var tneg *telecontrol.NegativeError // IEC 101's
	if errors.As(err, &tneg) && tneg.ASDU != nil {
		return fmt.Errorf("the station refused it (%s, %s)", tneg.ASDU.Type, tneg.ASDU.Cause)
	}
	return err
}

// returnInfo: how long a write waits for the station to report the point it commanded (its return information).
const returnInfo = 2 * time.Second

func (c *Conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: true}
		if err := c.write(ctx, w.GetItem(), w.GetValue()); err != nil {
			st.Ok, st.Error = false, refused(err).Error()
		}
		out[i] = st
	}
	return out, nil
}

func (c *Conn) write(ctx context.Context, it *pb.Item, pv *pb.Value) error {
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	v, err := drv.FromValue(pv)
	if err != nil {
		return err
	}
	o, err := tagOptions(it.GetOptionsJson())
	if err != nil {
		return err
	}
	if err := c.fits(a); err != nil {
		return err
	}
	if err := c.silent(); err != nil {
		return err
	}
	switch a.kind {
	case kindFunction:
		return c.function(ctx, it, a, o, v)
	case kindFile:
		var data []byte
		switch x := v.(type) {
		case []byte:
			data = x
		case string:
			data = []byte(x)
		default:
			return errors.New("a file is written as bytes or text")
		}
		files, ok := c.st.(Files)
		if !ok {
			return errors.New("this station has no file transfer")
		}
		fctx, cancel := context.WithTimeout(ctx, longRequest)
		defer cancel()
		return files.PutFile(fctx, a.ca, a.ioa, a.name, data)
	}
	return c.command(ctx, it, a, o, v)
}

// command sends a point's write as a command: selected first when asked, cancelled when its execution fails after a
// select; then it waits a moment for the station to report the point (its return information).
func (c *Conn) command(ctx context.Context, it *pb.Item, a addr, o opts, v any) error {
	kind := o.command
	var reported asdu.TypeID
	if kind == "" || parameterKind[kind] != 0 {
		reported = c.reportedType(a.key(), time.Now().Add(c.cfg.timeout()))
	}
	if kind == "" {
		var err error
		if kind, err = commandOf(reported, it.GetWireType()); err != nil {
			return err
		}
	}
	ioa := a.ioa
	if o.commandAddress != 0 {
		ioa = o.commandAddress
	}
	if parameterKind[kind] != 0 || kind == cmdActivation { // confirmed, with no return information to wait for
		p, err := parameter(kind, ioa, reported, it.GetWireType(), v)
		if err != nil {
			return err
		}
		return c.st.Parameter(ctx, a.ca, p)
	}
	mk, err := build(kind, ioa, v, o.qualifier)
	if err != nil {
		return err
	}
	sel := c.cfg.Control == "select-execute"
	if o.sel != nil {
		sel = *o.sel
	}
	if kind == cmdBitstring {
		sel = false // a bitstring command has no select
	}
	timed := c.cfg.CommandTime
	if o.timeTag != nil {
		timed = *o.timeTag
	}
	at := func() time.Time {
		if timed {
			return time.Now()
		}
		return time.Time{}
	}
	answered := make(chan struct{}, 1)
	stop := c.Listen(func(k string, _ Report) {
		if k == a.key() {
			select {
			case answered <- struct{}{}:
			default:
			}
		}
	})
	defer stop()
	if sel {
		if err := c.st.Command(ctx, a.ca, mk(true, at())); err != nil {
			return fmt.Errorf("select: %w", err)
		}
		if err := c.st.Command(ctx, a.ca, mk(false, at())); err != nil {
			dctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
			_ = c.st.Deactivate(dctx, a.ca, mk(true, at()))
			cancel()
			return fmt.Errorf("execute: %w", err)
		}
	} else if err := c.st.Command(ctx, a.ca, mk(false, at())); err != nil {
		return err
	}
	select {
	case <-answered:
	case <-time.After(returnInfo):
	case <-ctx.Done():
	}
	return nil
}

// function runs a station function.
func (c *Conn) function(ctx context.Context, it *pb.Item, a addr, o opts, v any) error {
	n, nerr := numeric(v)
	ca := c.wire(a.ca)
	switch a.fn {
	case fnInterrogation: // the value is the group, 1 to 16; 0 or a bit is the whole station
		qoi := asdu.QOIStation
		if _, isBit := v.(bool); !isBit && nerr == nil && n != 0 {
			if qoi = asdu.QOIGroup(int(n)); qoi == 0 || n != math.Trunc(n) {
				return fmt.Errorf("an interrogation group is 1 to 16 (0: the whole station), not %v", v)
			}
		}
		ictx, cancel := context.WithTimeout(ctx, longRequest)
		defer cancel()
		// One under way would refuse it (an identical request pending): it is asked once that one has ended.
		deadline, _ := ictx.Deadline()
		c.settled(deadline)
		c.begin()
		defer c.end()
		answers, err := c.st.Interrogate(ictx, ca, qoi)
		if err != nil {
			return err
		}
		c.delivered(answers)
	case fnCounterInterrogation: // the value is the freeze: 0 read, 1 freeze, 2 freeze and reset, 3 reset
		freeze := uint8(0)
		if _, isBit := v.(bool); !isBit {
			if nerr != nil || n < 0 || n > 3 || n != math.Trunc(n) {
				return fmt.Errorf("a counter interrogation is 0 (read), 1 (freeze), 2 (freeze and reset) or 3 (reset), not %v", v)
			}
			freeze = uint8(n)
		}
		request, _ := counterRequest(o.counterGroup)
		// one under way would refuse it (an identical request pending): it is asked once that one has ended
		c.settled(time.Now().Add(longRequest))
		return c.countersOf(ca, request, freeze)
	case fnClockSync: // the station's clock is set to the gateway's, or to the time a DATETIME point writes
		t := time.Now()
		if at, ok := TimeOf(v); ok && it.GetWireType() == pb.WireType_DATETIME {
			t = at
		}
		if err := c.st.ClockSync(ctx, ca, t); err != nil {
			return err
		}
	case fnTest:
		if err := c.st.TestCommand(ctx, ca); err != nil {
			return err
		}
	case fnSwitchover: // data transfer moves to the next path that stands by
		if c.opt.Switchover == nil {
			return errors.New("the connection has one path to the station: add redundant paths to switch over")
		}
		if err := c.opt.Switchover(ctx); err != nil {
			return err
		}
	case fnDelay: // the line's delay measured and sent to the station, which corrects the clock synchronisations by it
		if err := c.acquireDelay(ctx, ca); err != nil {
			return err
		}
	case fnResetProcess: // 1 (or a bit) is a general reset, 2 resets the pending events with time tags
		q := asdu.ResetProcessGeneral
		if _, isBit := v.(bool); !isBit {
			if nerr != nil || (n != 1 && n != 2) {
				return fmt.Errorf("a reset is 1 (the whole process) or 2 (the pending events with time tags), not %v", v)
			}
			q = uint8(n)
		}
		if err := c.st.ResetProcess(ctx, ca, q); err != nil {
			return err
		}
	}
	c.completed(ca, a.fn)
	return nil
}

// Command: how a write acts (driver.Commander), for the stations of 101 and 104. A function (an interrogation, a
// clock synchronization, a test; a BOOL only says to run it) runs when written; a point's write is a command (single,
// double, step, set point, bitstring) or the activation of parameters, and a file is written. A parameter of a
// measured value (a threshold, a smoothing factor, a limit) is a value the station keeps.
func Command(it *pb.Item) drv.Command {
	a, err := parse(it.GetAddress())
	if err != nil {
		return drv.NotCommand
	}
	switch a.kind {
	case kindFunction:
		return drv.Trigger
	case kindFile:
		return drv.Control
	}
	if o, err := tagOptions(it.GetOptionsJson()); err == nil && parameterKind[o.command] != 0 {
		return drv.NotCommand
	}
	return drv.Control
}
