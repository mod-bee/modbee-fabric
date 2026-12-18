// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	if err := c.silent(); err != nil {
		return nil, err
	}
	out := make([]*pb.Value, len(items))
	deadline := time.Now().Add(firstReport)
	for i, it := range items {
		k, a, ok := keyOf(it)
		var r iec60870.Report
		if ok {
			r, ok = c.fetch(ctx, k, a, it, deadline)
		}
		if !ok {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, iec60870.NowMs())
			continue
		}
		out[i] = iec60870.ValueOf(it, r)
	}
	return out, nil
}

// fetch is an item's value: what the relay reports, asked for where IEC 103 has a request for it.
func (c *conn) fetch(ctx context.Context, k string, a addr, it *pb.Item, deadline time.Time) (iec60870.Report, bool) {
	switch a.kind {
	case kindGeneric:
		kod, _ := kodOf(it.GetOptionsJson())
		if kod == kodDirectory {
			return c.directory(ctx, iec103.GIN{Group: a.group, Entry: a.entry})
		}
		res, err := c.cl.ReadEntry(ctx, iec103.GIN{Group: a.group, Entry: a.entry}, kod)
		if err != nil {
			return iec60870.Report{}, false
		}
		c.keepSets(res.Sets, res.Cause)
	case kindDisturbances:
		faults, err := c.cl.DisturbanceList(ctx, iec103.FunctionType(a.fun))
		if err != nil {
			return iec60870.Report{}, false
		}
		c.keepFaults(a.fun, faults)
	case kindDisturbance:
		if r, ok := c.Last(k); ok { // a record does not change
			return r, true
		}
		if err := c.disturbance(a); err != nil {
			return iec60870.Report{}, false
		}
	case kindIdentification:
		if id := c.cl.Identification(); id != nil {
			c.onASDU(id)
		}
	case kindPoint, kindMeasurand:
		for {
			if r, ok := c.Last(k); ok {
				return r, true
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				return iec60870.Report{}, false
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return c.Last(k)
}

// directory reads every attribute of a generic entry (INF 243): its value, description, range, unit... as JSON.
func (c *conn) directory(ctx context.Context, gin iec103.GIN) (iec60870.Report, bool) {
	res, err := c.cl.ReadDirectory(ctx, gin)
	if err != nil || res.Cause == iec103.CauseGenericReadInvalid {
		return iec60870.Report{}, false
	}
	now := iec60870.NowMs()
	attrs := make([]any, 0, len(res.Elements))
	for _, e := range res.Elements {
		r := genericReport(iec103.DataSet{GIN: gin, KOD: e.KOD, Value: e.Value}, res.Cause, now)
		attrs = append(attrs, r.Fields)
	}
	r := iec60870.Report{Value: fmt.Sprintf("%d attributes", len(attrs)), Quality: drv.QualityGood, At: now,
		Fields: map[string]any{"group": int64(gin.Group), "entry": int64(gin.Entry), "attributes": attrs}}
	c.Keep(genericKey(gin, kodDirectory), r)
	return r, true
}

// disturbance transfers a recorded disturbance and keeps it: its description, tags and channels.
func (c *conn) disturbance(a addr) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.disturbanceTimeout())
	defer cancel()
	d, err := c.cl.Disturbance(ctx, iec103.FunctionType(a.fun), a.fan)
	if d == nil {
		return err
	}
	var q uint32 = drv.QualityGood
	if err != nil { // negative acknowledged: the record as it came
		q = drv.QualityLastKnown
	}
	tags := make([]any, len(d.Tags))
	for i, t := range d.Tags {
		tags[i] = map[string]any{"position": int64(t.Pos), "functionType": int64(t.Fun), "informationNumber": int64(t.Inf), "value": int64(t.DPI), "state": t.DPI.String()}
	}
	channels := make([]any, len(d.Channels))
	for i, ch := range d.Channels {
		vs := make([]any, len(ch.Values))
		for j, v := range ch.Values {
			vs[j] = int64(v)
		}
		channels[i] = map[string]any{"channel": int64(ch.ACC), "primaryRated": float64(ch.RPV), "secondaryRated": float64(ch.RSV), "factor": float64(ch.RFA), "values": vs}
	}
	at := stamp(d.Start, iec60870.NowMs())
	c.Keep(a.key(), iec60870.Report{Value: fmt.Sprintf("fault %d: %d tags, %d channels", d.FAN, len(d.Tags), len(d.Channels)), Quality: q, At: at,
		Fields: map[string]any{"functionType": int64(d.Fun), "fault": int64(d.FAN), "faultsInNetwork": int64(d.NOF), "intervalUs": int64(d.Interval),
			"start": timeText(at), "complete": err == nil, "tags": tags, "channels": channels}})
	return nil
}

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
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

// refused says what a relay's refusal means.
func refused(err error) error {
	switch {
	case errors.Is(err, iec103.ErrNegative):
		return fmt.Errorf("the relay refused it: %w", err)
	case errors.Is(err, iec103.ErrInvalid):
		return fmt.Errorf("the standard does not allow it: %w", err)
	}
	return err
}

func (c *conn) write(ctx context.Context, it *pb.Item, pv *pb.Value) error {
	a, err := parse(it.GetAddress())
	if err != nil {
		return err
	}
	v, err := drv.FromValue(pv)
	if err != nil {
		return err
	}
	if err := c.silent(); err != nil {
		return err
	}
	switch a.kind {
	case kindPoint:
		dco, err := command(v)
		if err != nil {
			return err
		}
		// The change of state follows the acknowledgement (clause 7.4.4): the write waits a moment for it.
		changed := make(chan struct{}, 1)
		stop := c.Listen(func(k string, r iec60870.Report) {
			if k == a.key() && r.Value == int64(dco) {
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		})
		defer stop()
		if err := c.cl.Command(ctx, iec103.FunctionType(a.fun), iec103.InfoNumber(a.inf), dco); err != nil {
			return err
		}
		select {
		case <-changed:
		case <-time.After(returnInfo):
		case <-ctx.Done():
		}
		return nil
	case kindGeneric:
		if kod, _ := kodOf(it.GetOptionsJson()); kod != iec103.KODActualValue {
			return errors.New("only a generic entry's actual value is written")
		}
		return c.writeGeneric(ctx, iec103.GIN{Group: a.group, Entry: a.entry}, v)
	case kindFunction:
		switch a.fn {
		case fnInterrogation:
			return c.interrogate(ctx)
		case fnGenericInterrogation:
			sets, err := c.cl.GenericInterrogation(ctx)
			if err != nil {
				return err
			}
			c.keepSets(sets, 0)
			c.completed(fnGenericInterrogation)
			return nil
		case fnClockSync: // the relay's clock is set to the gateway's, or to the time a DATETIME point writes
			t := time.Now()
			if at, ok := iec60870.TimeOf(v); ok && it.GetWireType() == pb.WireType_DATETIME {
				t = at
			}
			return c.clockSync(ctx, t)
		}
	}
	return errors.New("this is read only")
}

// returnInfo: how long a general command's write waits for the relay to report the change of state.
const returnInfo = 2 * time.Second

// command is a general command's DCO for a written value: a bit is ON or OFF, a number the code 1 (OFF) or 2 (ON).
func command(v any) (iec103.DPI, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return iec103.DPIOn, nil
		}
		return iec103.DPIOff, nil
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v)), 64)
	if err == nil && (n == 1 || n == 2) {
		return iec103.DPI(n), nil
	}
	return 0, fmt.Errorf("a general command is 1 (OFF) or 2 (ON), not %v", v)
}

// writeGeneric writes a generic entry's actual value with execution (INF 250), in the data type and size the relay
// gives it.
func (c *conn) writeGeneric(ctx context.Context, gin iec103.GIN, v any) error {
	res, err := c.cl.ReadEntry(ctx, gin, iec103.KODActualValue)
	if err != nil {
		return fmt.Errorf("reading the entry's data type: %w", err)
	}
	if res.Cause == iec103.CauseGenericReadInvalid || len(res.Sets) == 0 {
		return errors.New("the relay has no such generic entry")
	}
	cur := res.Sets[0].Value
	var val iec103.Value
	text := fmt.Sprint(v)
	switch cur.Type {
	case iec103.DataASCII:
		s := text
		if len(s) < int(cur.Size) {
			s += strings.Repeat(" ", int(cur.Size)-len(s))
		}
		if len(s) > int(cur.Size) {
			return fmt.Errorf("the entry holds %d characters", cur.Size)
		}
		val = iec103.ASCII(s)
	case iec103.DataUint, iec103.DataInt, iec103.DataFloat32, iec103.DataFloat64:
		n, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if b, ok := v.(bool); ok {
			n, err = map[bool]float64{true: 1, false: 0}[b], nil
		}
		if err != nil {
			return fmt.Errorf("%v is not a number", v)
		}
		switch cur.Type {
		case iec103.DataUint:
			if n < 0 || n != math.Trunc(n) || n >= math.Pow(2, 8*float64(cur.Size)) {
				return fmt.Errorf("the entry is a whole number 0 to %v", math.Pow(2, 8*float64(cur.Size))-1)
			}
			val = iec103.Uints(iec103.DataUint, int(cur.Size), uint64(n))
		case iec103.DataInt:
			lim := math.Pow(2, 8*float64(cur.Size)-1)
			if n != math.Trunc(n) || n < -lim || n >= lim {
				return fmt.Errorf("the entry is a whole number %v to %v", -lim, lim-1)
			}
			val = iec103.Ints(int(cur.Size), int64(n))
		case iec103.DataFloat32:
			val = iec103.Float32s(float32(n))
		default:
			val = iec103.Float64s(n)
		}
	default:
		return fmt.Errorf("the gateway does not write generic data of type %d", cur.Type)
	}
	if _, err := c.cl.GenericWrite(ctx, iec103.InfWriteExecute, iec103.DataSet{GIN: gin, KOD: iec103.KODActualValue, Value: val}); err != nil {
		return err
	}
	if res, err := c.cl.ReadEntry(ctx, gin, iec103.KODActualValue); err == nil {
		c.keepSets(res.Sets, res.Cause)
	}
	return nil
}

// minPoll: a subscription asks the relay for generic data and its disturbances at most this often.
const minPoll = time.Second

// Subscribe passes every report of these items on as it arrives (with what is known now first). Generic entries, which
// the relay sends only when asked, are asked for every period. A list of recorded disturbances is asked for until the
// relay answers once: after that the relay sends it by itself, on a new disturbance, after a transfer and after a
// general interrogation (IEC 60870-5-103 7.4.7). A recorded disturbance is transferred once.
func (c *conn) Subscribe(_ context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	var asked []*pb.Item
	stop := c.Follow(items, func(it *pb.Item) (string, bool) {
		k, a, ok := keyOf(it)
		if ok && (a.kind == kindGeneric || a.kind == kindDisturbances || a.kind == kindDisturbance || a.kind == kindIdentification) {
			asked = append(asked, it)
		}
		return k, ok
	}, send)
	ctx, cancel := context.WithCancel(context.Background())
	if len(asked) > 0 {
		go func() {
			every := max(time.Duration(periodMs)*time.Millisecond, minPoll)
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				left := asked[:0]
				for _, it := range asked {
					k, a, ok := keyOf(it)
					if !ok {
						continue
					}
					rctx, rcancel := context.WithTimeout(ctx, c.cfg.timeout())
					_, got := c.fetch(rctx, k, a, it, time.Now())
					rcancel()
					if !got || a.kind != kindDisturbances {
						left = append(left, it)
					}
				}
				if asked = left; len(asked) == 0 {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-c.done:
					return
				case <-t.C:
				}
			}
		}()
	}
	return func() { cancel(); stop() }, nil
}

// Browse lists what the relay holds: from "" its identification, functions, the points it reported (named as the
// standard's tables name them), its generic data ("generic") and its recorded disturbances; "generic" lists the
// groups, "generic/<group>" a group's entries.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.silent(); err != nil {
		return err
	}
	sent := 0
	node := func(n *pb.BrowseNode) error {
		if req.GetLimit() > 0 && sent >= int(req.GetLimit()) {
			return errLimit
		}
		sent++
		return send(n)
	}
	var err error
	switch from := req.GetFrom(); {
	case from == "":
		err = c.browseRoot(ctx, node)
	case from == "generic":
		err = c.browseGroups(ctx, node)
	case strings.HasPrefix(from, "generic/"):
		g, perr := strconv.Atoi(strings.TrimPrefix(from, "generic/"))
		if perr != nil || g < 0 || g > 255 {
			return fmt.Errorf("%q is not a generic group (generic/1)", from)
		}
		err = c.browseGroup(ctx, uint8(g), node)
	default:
		return fmt.Errorf("%q is not something the relay lists (generic, generic/1)", from)
	}
	if errors.Is(err, errLimit) {
		return nil
	}
	return err
}

var errLimit = errors.New("the browse limit is reached")

func (c *conn) browseRoot(ctx context.Context, node func(*pb.BrowseNode) error) error {
	for _, n := range []*pb.BrowseNode{
		{Address: "identification", Name: "Identification", Readable: true, WireType: pb.WireType_JSON, Count: 1, Description: "The relay's identification (ASDU 5)"},
		{Address: fnInterrogation, Name: "General interrogation", Readable: true, Writable: true, WireType: pb.WireType_DATETIME, Count: 1,
			Description: "Write anything to interrogate the relay; it reads as when it last completed."},
		{Address: fnGenericInterrogation, Name: "Generic data interrogation", Readable: true, Writable: true, WireType: pb.WireType_DATETIME, Count: 1,
			Description: "Write anything to read all generic data; it reads as when it last completed."},
		{Address: fnClockSync, Name: "Clock synchronisation", Readable: true, Writable: true, WireType: pb.WireType_DATETIME, Count: 1,
			Description: "Write anything to set the relay's clock to the gateway's; it reads as when it last completed."},
		{Address: "generic", Name: "Generic data", HasChildren: true, Description: "The relay's generic data entries by group"},
	} {
		if err := node(n); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.timeout())
	defer cancel()
	_ = c.interrogate(ctx)                      // the indications it holds
	if id := c.cl.Identification(); id != nil { // it identifies itself after each start of the link
		fun := uint8(id.Fun)
		if err := node(drv.Described(&pb.BrowseNode{Address: addr{kind: kindDisturbances, fun: fun}.key(), Name: "Recorded disturbances", Readable: true,
			WireType: pb.WireType_JSON, Count: 1}, drv.Say("The list of recorded disturbances of function type {fun}; a fault reads as {fun}/disturbance/<fault>", "fun", fun))); err != nil {
			return err
		}
	}
	keys := c.Keys()
	sort.Strings(keys)
	for _, k := range keys {
		a, err := parse(k)
		if err != nil || (a.kind != kindPoint && a.kind != kindMeasurand) {
			continue
		}
		r, _ := c.Last(k)
		w := pb.WireType_UINT8
		if !r.Coded {
			w = pb.WireType_FLOAT32
		}
		if err := node(&pb.BrowseNode{Address: k, Name: name(a), Readable: true, Writable: r.Coded && a.kind == kindPoint, WireType: w, Count: 1,
			Description: describe(r.Coded, a)}); err != nil {
			return err
		}
	}
	return nil
}

// name is what the standard's tables call a point, with its address.
func name(a addr) string {
	for _, s := range iec103.StandardInfo(iec103.Monitor, iec103.InfoNumber(a.inf)) {
		ok := len(s.Funs) == 0
		for _, f := range s.Funs {
			ok = ok || uint8(f) == a.fun
		}
		if ok && s.Name != "" {
			if a.kind == kindMeasurand {
				return fmt.Sprintf("%s, value %d (%d/%d/%d)", s.Name, a.index, a.fun, a.inf, a.index)
			}
			return fmt.Sprintf("%s (%d/%d)", s.Name, a.fun, a.inf)
		}
	}
	return a.key()
}

func describe(coded bool, a addr) string {
	switch {
	case coded:
		return "Indication: 1 OFF, 2 ON; written as a general command"
	case a.kind == kindMeasurand:
		return "One measurand: a fraction of the full scale (1.2 or 2.4 times the rated value)"
	}
	return "Measurands: the first value; each reads as its own point"
}

func (c *conn) browseGroups(ctx context.Context, node func(*pb.BrowseNode) error) error {
	res, err := c.cl.ReadHeadings(ctx)
	if err != nil {
		return nil // a relay without generic data lists none
	}
	for _, s := range res.Sets {
		if err := node(&pb.BrowseNode{Address: fmt.Sprintf("generic/%d", s.GIN.Group), Name: fmt.Sprintf("Group %d: %s", s.GIN.Group, strings.TrimSpace(s.Value.Text())),
			Parent: "generic", HasChildren: true}); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) browseGroup(ctx context.Context, g uint8, node func(*pb.BrowseNode) error) error {
	res, err := c.cl.ReadGroup(ctx, g, iec103.KODDescription)
	if err != nil {
		return nil
	}
	for _, s := range res.Sets {
		if s.GIN.Entry == 0 || s.Value.Type == iec103.DataGRC {
			continue
		}
		if err := node(&pb.BrowseNode{Address: fmt.Sprintf("generic/%d/%d", s.GIN.Group, s.GIN.Entry), Name: fmt.Sprintf("%s (%d/%d)", strings.TrimSpace(s.Value.Text()), s.GIN.Group, s.GIN.Entry),
			Parent: fmt.Sprintf("generic/%d", g), Readable: true, Writable: true, WireType: pb.WireType_JSON, Count: 1,
			Description: "A generic entry: its actual value, or another kind of description (the point's options)"}); err != nil {
			return err
		}
	}
	return nil
}
