// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"
	"github.com/otfabric/go-opcua/uafx"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// ── methods ─────────────────────────────────────────────────────────────────────────────────────────────────────────

// call calls a method point: the written value is its input arguments (an array, one value for a single argument,
// null for none), each typed by the method's declared InputArguments. The outputs become the point's value, an object
// by the declared output names (an array when the method declares none).
func (c *conn) call(ctx context.Context, it *pb.Item, o *tagOptions, v any) error {
	obj, err := c.nodeID(ctx, o.ObjectID)
	if err != nil {
		return refused("the method's object %s: %v", o.ObjectID, err)
	}
	method, err := c.nodeID(ctx, it.GetAddress())
	if err != nil {
		return refused("%v", err)
	}
	ins, outs, err := c.c.MethodArguments(ctx, obj, method)
	if err != nil {
		return err
	}
	var args []any
	switch x := v.(type) {
	case nil:
	case []any:
		args = x
		if len(ins) == 1 {
			if r := ins[0].ValueRank; r >= 0 || r == -3 || r == -2 {
				args = []any{x} // one array argument, not its elements as arguments
			}
		}
	default:
		args = []any{x}
	}
	if ins != nil && len(args) != len(ins) {
		return refused("the method takes %d argument(s) (%s), not %d", len(ins), argNames(ins), len(args))
	}
	vars := make([]*ua.Variant, len(args))
	for i, a := range args {
		t := ua.TypeIDNull
		if ins != nil {
			t = typeOf(ins[i].DataType)
		}
		vv, err := variantOf(t, a)
		if err != nil {
			return refused("argument %d: %v", i+1, err)
		}
		vars[i] = vv
	}
	res, err := c.c.Call(ctx, &ua.CallMethodRequest{ObjectID: obj, MethodID: method, InputArguments: vars})
	if err != nil {
		return err
	}
	if res.StatusCode != ua.StatusOK {
		for i, s := range res.InputArgumentResults {
			if s != ua.StatusOK {
				return refused("argument %d: %v", i+1, s)
			}
		}
		return res.StatusCode
	}
	var out any
	if len(outs) == len(res.OutputArguments) && len(outs) > 0 {
		m := map[string]any{}
		for i, a := range outs {
			m[a.Name] = variantJSON(res.OutputArguments[i])
		}
		out = m
	} else {
		arr := make([]any, len(res.OutputArguments))
		for i, a := range res.OutputArguments {
			arr[i] = variantJSON(a)
		}
		out = arr
	}
	c.local.set(localKey(it), drv.ToValue(it.GetItemId(), out, time.Now().UnixMilli()))
	return nil
}

func argNames(as []*ua.Argument) string {
	s := ""
	for i, a := range as {
		if i > 0 {
			s += ", "
		}
		s += a.Name
	}
	return s
}

func variantJSON(v *ua.Variant) any {
	if v == nil {
		return nil
	}
	return goValue(v.Value())
}

// ── history ─────────────────────────────────────────────────────────────────────────────────────────────────────────

// readHistory reads a history point: the samples (or events) of the last historyWindowS, as a JSON array of
// {"t": time, "v": value, "q": quality} (events: the events' own JSON). A refusal is the point's bad quality; only a
// lost connection is an error.
func (c *conn) readHistory(ctx context.Context, it *pb.Item, o *tagOptions) (*pb.Value, error) {
	now := time.Now()
	v, err := c.history(ctx, it, o, now.Add(-o.window()), now)
	if err != nil {
		if c.connLost(err) {
			return nil, err
		}
		return drv.Bad(it.GetItemId(), drv.QualityBad, now.UnixMilli()), nil
	}
	return drv.ToValue(it.GetItemId(), v, now.UnixMilli()), nil
}

func (c *conn) pollHistory(ctx context.Context, items []*pb.Item, periodMs uint32, report func([]*pb.Value)) {
	t := time.NewTicker(time.Duration(max(periodMs, 100)) * time.Millisecond)
	defer t.Stop()
	for {
		vals, err := c.Read(ctx, items)
		if err == nil {
			report(vals)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type sample struct {
	T string `json:"t"`
	V any    `json:"v"`
	Q uint32 `json:"q"`
}

func samples(dvs []*ua.DataValue) []sample {
	out := make([]sample, 0, len(dvs))
	for _, dv := range dvs {
		s := sample{T: dv.SourceTimestamp.UTC().Format(time.RFC3339Nano), Q: quality(dv.Status)}
		if dv.SourceTimestamp.IsZero() {
			s.T = dv.ServerTimestamp.UTC().Format(time.RFC3339Nano)
		}
		if dv.Value != nil {
			s.V = goValue(dv.Value.Value())
		}
		out = append(out, s)
	}
	return out
}

func (c *conn) history(ctx context.Context, it *pb.Item, o *tagOptions, start, end time.Time) (any, error) {
	n, err := c.nodeID(ctx, it.GetAddress())
	if err != nil {
		return nil, err
	}
	nodes := []*ua.HistoryReadValueID{{NodeID: n, IndexRange: o.IndexRange, DataEncoding: &ua.QualifiedName{}}}
	interval := float64(o.ProcessingIntervalMs)
	if interval == 0 {
		interval = float64(o.window().Milliseconds()) / 60
	}
	var r *ua.HistoryReadResponse
	var details any
	switch o.History {
	case "events":
		var out []map[string]any
		for ev, err := range c.c.ReadEventHistoryAll(ctx, n, start, end, eventFilter(o), min(o.maxValues(), 1000)) {
			if err != nil {
				return nil, err
			}
			if m, _ := eventJSON(o, &ua.EventFieldList{EventFields: ev.EventFields}); m != nil {
				out = append(out, m)
			}
			if uint32(len(out)) >= o.maxValues() {
				break
			}
		}
		return out, nil
	case "", "raw":
		dvs, err := c.c.ReadHistory(ctx, n, start, end, o.maxValues())
		if err != nil {
			return nil, err
		}
		return samples(dvs), nil
	case "modified":
		d := &ua.ReadRawModifiedDetails{IsReadModified: true, StartTime: start, EndTime: end, NumValuesPerNode: o.maxValues()}
		details = d
		r, err = c.c.HistoryReadRawModified(ctx, nodes, d)
	case "processed":
		d := &ua.ReadProcessedDetails{StartTime: start, EndTime: end, ProcessingInterval: interval,
			AggregateType:          []*ua.NodeID{ua.NewNumericNodeID(0, aggregates[o.Aggregate])},
			AggregateConfiguration: &ua.AggregateConfiguration{UseServerCapabilitiesDefaults: true}}
		details = d
		r, err = c.c.HistoryReadProcessed(ctx, nodes, d)
	case "atTime":
		var times []time.Time
		step := time.Duration(interval) * time.Millisecond
		for t := start; !t.After(end) && uint32(len(times)) < o.maxValues(); t = t.Add(step) {
			times = append(times, t)
		}
		d := &ua.ReadAtTimeDetails{ReqTimes: times, UseSimpleBounds: true}
		details = d
		r, err = c.c.HistoryReadAtTime(ctx, nodes, d)
	}
	if err != nil {
		return nil, err
	}
	if len(r.Results) == 0 {
		return nil, fmt.Errorf("no history result")
	}
	res := r.Results[0]
	if res.StatusCode != ua.StatusOK && quality(res.StatusCode) == drv.QualityBad {
		return nil, res.StatusCode
	}
	if len(res.ContinuationPoint) > 0 {
		_, _ = c.c.HistoryReleaseContinuationPoints(ctx, details, &ua.HistoryReadValueID{NodeID: n, ContinuationPoint: res.ContinuationPoint})
	}
	if res.HistoryData == nil {
		return []sample{}, nil
	}
	switch hd := res.HistoryData.Value.(type) {
	case *ua.HistoryData:
		return samples(hd.DataValues), nil
	case *ua.HistoryModifiedData:
		return samples(hd.DataValues), nil
	}
	return nil, fmt.Errorf("history of an unexpected kind %T", res.HistoryData.Value)
}

// updateHistory writes to a history point: samples ({"t":…,"v":…} or an array of them) are inserted or replace the
// ones at their times, typed as the node's DataType; {"deleteFrom":…,"deleteTo":…} deletes a time range,
// {"deleteAt":[…]} the samples at those times, and on an event history {"deleteEvents":[eventId…]} those events.
func (c *conn) updateHistory(ctx context.Context, it *pb.Item, o *tagOptions, v any) error {
	n, err := c.nodeID(ctx, it.GetAddress())
	if err != nil {
		return refused("%v", err)
	}
	check := func(r *ua.HistoryUpdateResponse, err error) error {
		if err != nil {
			return err
		}
		for _, res := range r.Results {
			if quality(res.StatusCode) == drv.QualityBad {
				return res.StatusCode
			}
			for _, s := range res.OperationResults {
				if quality(s) == drv.QualityBad {
					return s
				}
			}
		}
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		if ids, ok := m["deleteEvents"].([]any); ok {
			var evs [][]byte
			for _, x := range ids {
				s, _ := x.(string)
				b, err := base64.StdEncoding.DecodeString(s)
				if err != nil {
					return refused("deleteEvents takes the events' eventIds")
				}
				evs = append(evs, b)
			}
			return check(c.c.HistoryDeleteEvents(ctx, &ua.DeleteEventDetails{NodeID: n, EventIDs: evs}))
		}
		for key, perform := range map[string]ua.PerformUpdateType{"insertEvents": ua.PerformUpdateTypeInsert,
			"replaceEvents": ua.PerformUpdateTypeReplace, "updateEvents": ua.PerformUpdateTypeUpdate} {
			if evs, ok := m[key].([]any); ok {
				return c.updateEvents(ctx, n, perform, evs, check)
			}
		}
		if o.History == "events" {
			return refused("an event history takes {\"insertEvents\"|\"replaceEvents\"|\"updateEvents\":[{…}]} or {\"deleteEvents\":[eventId…]}")
		}
		if from, ok := m["deleteFrom"]; ok {
			s, err1 := timeOf(from)
			e, err2 := timeOf(m["deleteTo"])
			if err1 != nil || err2 != nil {
				return refused("deleteFrom and deleteTo are times")
			}
			return check(c.c.HistoryDeleteRawModified(ctx, &ua.DeleteRawModifiedDetails{NodeID: n, StartTime: s, EndTime: e}))
		}
		if at, ok := m["deleteAt"].([]any); ok {
			var ts []time.Time
			for _, x := range at {
				t, err := timeOf(x)
				if err != nil {
					return refused("deleteAt takes times")
				}
				ts = append(ts, t)
			}
			return check(c.c.HistoryDeleteAtTime(ctx, &ua.DeleteAtTimeDetails{NodeID: n, ReqTimes: ts}))
		}
		v = []any{m}
	}
	if o.History == "events" {
		return refused("an event history takes {\"insertEvents\"|\"replaceEvents\"|\"updateEvents\":[{…}]} or {\"deleteEvents\":[eventId…]}")
	}
	list, ok := v.([]any)
	if !ok {
		return refused("a history point takes samples: [{\"t\":\"2026-10-27T10:00:00Z\",\"v\":42}]")
	}
	attrs, err := c.c.Node(n).Attributes(ctx, ua.AttributeIDDataType)
	if err != nil {
		return err
	}
	var t ua.TypeID
	if dt, ok := attrs[0].Value.Value().(*ua.NodeID); ok {
		t = typeOf(dt)
	}
	var dvs []*ua.DataValue
	for i, x := range list {
		s, ok := x.(map[string]any)
		if !ok {
			return refused("sample %d is not {\"t\":…,\"v\":…}", i+1)
		}
		ts, err := timeOf(s["t"])
		if err != nil {
			return refused("sample %d: %v", i+1, err)
		}
		vv, err := variantOf(t, s["v"])
		if err != nil {
			return refused("sample %d: %v", i+1, err)
		}
		dvs = append(dvs, &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
			Value: vv, SourceTimestamp: ts, ServerTimestamp: time.Now()})
	}
	return check(c.c.HistoryUpdateData(ctx, &ua.UpdateDataDetails{NodeID: n, PerformInsertReplace: ua.PerformUpdateTypeUpdate, UpdateValues: dvs}))
}

// eventFieldTypes are the built-in types of the base event fields a written event names.
var eventFieldTypes = map[string]ua.TypeID{
	"EventId": ua.TypeIDByteString, "EventType": ua.TypeIDNodeID, "SourceNode": ua.TypeIDNodeID, "SourceName": ua.TypeIDString,
	"Time": ua.TypeIDDateTime, "ReceiveTime": ua.TypeIDDateTime, "LocalTime": ua.TypeIDNull, "Message": ua.TypeIDLocalizedText,
	"Severity": ua.TypeIDUint16,
}

// updateEvents inserts, replaces or updates events in a node's event history: each event a JSON object of its fields by
// browse path ({"EventType":"i=2041","Time":"…","Message":"…","Severity":300,"3:Batch":"B-7"}); EventId is base64.
// Insert and update need EventType and Time; replace and update find the event by its EventId.
func (c *conn) updateEvents(ctx context.Context, n *ua.NodeID, perform ua.PerformUpdateType, evs []any, check func(*ua.HistoryUpdateResponse, error) error) error {
	fieldSet := map[string]bool{}
	for i, e := range evs {
		m, ok := e.(map[string]any)
		if !ok {
			return refused("event %d is not an object of its fields", i+1)
		}
		for k := range m {
			fieldSet[k] = true
		}
	}
	fields := make([]string, 0, len(fieldSet))
	for k := range fieldSet {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	filter := ua.NewEventFilter().TypeDefinition(ua.NewNumericNodeID(0, id.BaseEventType)).SelectPaths(fields...).Build()
	var data []*ua.HistoryEventFieldList
	for i, e := range evs {
		m := e.(map[string]any)
		row := &ua.HistoryEventFieldList{}
		for _, f := range fields {
			v, ok := m[f]
			if !ok || v == nil {
				row.EventFields = append(row.EventFields, ua.MustVariant(nil))
				continue
			}
			vv, err := eventFieldVariant(f, v)
			if err != nil {
				return refused("event %d, %s: %v", i+1, f, err)
			}
			row.EventFields = append(row.EventFields, vv)
		}
		data = append(data, row)
	}
	return check(c.c.HistoryUpdateEvents(ctx, &ua.UpdateEventDetails{NodeID: n, PerformInsertReplace: perform, Filter: filter, EventData: data}))
}

func eventFieldVariant(field string, v any) (*ua.Variant, error) {
	switch eventFieldTypes[field] {
	case ua.TypeIDByteString:
		s, _ := v.(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("base64 text")
		}
		return ua.NewVariant(b)
	case ua.TypeIDNodeID:
		s, _ := v.(string)
		n, err := ua.ParseNodeID(s)
		if err != nil {
			return nil, err
		}
		return ua.NewVariant(n)
	case ua.TypeIDDateTime:
		t, err := timeOf(v)
		if err != nil {
			return nil, err
		}
		return ua.NewVariant(t)
	case ua.TypeIDLocalizedText:
		return ua.NewVariant(ua.NewLocalizedText(fmt.Sprint(v)))
	case ua.TypeIDString, ua.TypeIDUint16:
		return variantOf(eventFieldTypes[field], v)
	}
	return variantOf(ua.TypeIDNull, v)
}

// ── query ───────────────────────────────────────────────────────────────────────────────────────────────────────────

// readQuery reads a query point: the nodes of the address's type (and its subtypes, unless includeSubTypes is false)
// the Query service finds, as [{"node":…,"type":…,"values":{field: value}}], following continuation points up to
// maxValues. A refusal (most servers do not offer Query) is the point's bad quality.
func (c *conn) readQuery(ctx context.Context, it *pb.Item, o *tagOptions) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	v, err := c.query(ctx, it, o)
	if err != nil {
		if c.connLost(err) {
			return nil, err
		}
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	return drv.ToValue(it.GetItemId(), v, now), nil
}

type queryRow struct {
	Node   string         `json:"node"`
	Type   string         `json:"type,omitempty"`
	Values map[string]any `json:"values"`
}

func (c *conn) query(ctx context.Context, it *pb.Item, o *tagOptions) ([]queryRow, error) {
	typ, err := c.nodeID(ctx, it.GetAddress())
	if err != nil {
		return nil, err
	}
	fields := o.queryFields()
	desc := &ua.NodeTypeDescription{TypeDefinitionNode: ua.NewExpandedNodeID(typ, "", 0), IncludeSubTypes: o.IncludeSubTypes == nil || *o.IncludeSubTypes}
	for _, f := range fields {
		rp, attr, err := queryField(f)
		if err != nil {
			return nil, err
		}
		desc.DataToReturn = append(desc.DataToReturn, &ua.QueryDataDescription{RelativePath: rp, AttributeID: attr})
	}
	res, err := c.c.QueryFirst(ctx, &ua.QueryFirstRequest{View: &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)},
		NodeTypes: []*ua.NodeTypeDescription{desc}, Filter: &ua.ContentFilter{}, MaxDataSetsToReturn: o.maxValues()})
	if err != nil {
		return nil, err
	}
	rows := []queryRow{}
	add := func(sets []*ua.QueryDataSet) {
		for _, d := range sets {
			r := queryRow{Values: map[string]any{}}
			if d.NodeID != nil {
				r.Node = d.NodeID.String()
			}
			if d.TypeDefinitionNode != nil {
				r.Type = d.TypeDefinitionNode.String()
			}
			for i, f := range fields {
				if i < len(d.Values) {
					r.Values[f] = variantJSON(d.Values[i])
				}
			}
			rows = append(rows, r)
		}
	}
	add(res.QueryDataSets)
	cp := res.ContinuationPoint
	for len(cp) > 0 && uint32(len(rows)) < o.maxValues() {
		next, err := c.c.QueryNext(ctx, &ua.QueryNextRequest{ContinuationPoint: cp})
		if err != nil {
			return nil, err
		}
		add(next.QueryDataSets)
		cp = next.RevisedContinuationPoint
	}
	if len(cp) > 0 {
		_, _ = c.c.QueryNext(ctx, &ua.QueryNextRequest{ContinuationPoint: cp, ReleaseContinuationPoint: true})
	}
	return rows, nil
}

// readFX is the server's OPC UA FX model (uafx.Inspect) as JSON: all of it when the address is the FxRoot, one
// AutomationComponent when it names one. A server without the model reads Bad.
func (c *conn) readFX(ctx context.Context, it *pb.Item) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	bad := func(err error) (*pb.Value, error) {
		if c.connLost(err) {
			return nil, err
		}
		return drv.Bad(it.GetItemId(), drv.QualityBad, now), nil
	}
	id, err := c.nodeID(ctx, it.GetAddress())
	if err != nil {
		return bad(err)
	}
	r, err := uafx.Inspect(ctx, c.c, uafx.Limits{})
	if err != nil {
		return bad(err)
	}
	if r.FxRoot == nil {
		return bad(errors.New("the server has no FxRoot"))
	}
	var shown any = r
	if id.String() != r.FxRoot.String() {
		shown = nil
		for i := range r.AutomationComponents {
			if r.AutomationComponents[i].NodeID != nil && r.AutomationComponents[i].NodeID.String() == id.String() {
				shown = r.AutomationComponents[i]
			}
		}
		if shown == nil {
			return bad(fmt.Errorf("%s is neither the FxRoot nor one of its AutomationComponents", id))
		}
	}
	b, err := json.Marshal(shown)
	if err != nil {
		return bad(err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return bad(err)
	}
	return drv.ToValue(it.GetItemId(), v, now), nil
}
