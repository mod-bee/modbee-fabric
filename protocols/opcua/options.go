// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A point's own options (its tag's `options`): what of the node it is, and how it is monitored. Its mode: "value"
// (default: an attribute within an IndexRange, sampled, queued and filtered by a deadband or an aggregate per interval,
// or reported when `triggeredBy` changes); "events" (each event the node notifies, as JSON; a JSON command written
// acknowledges, confirms, shelves… a condition); "method" (a method of `objectId` called by a write, its outputs the
// value); "history" (the last `historyWindowS`: raw, modified, processed, at-time, events; writes update it); "query"
// (the nodes of a type with their `queryFields`); "fx" (the server's OPC UA FX model, Part 81, as JSON: its
// AutomationComponents with their health, assets, functional entities and connection endpoints, its ConnectionManagers
// and what deviates; the address: the FxRoot, or one AutomationComponent).
type tagOptions struct {
	Mode               string   `json:"mode"`
	Attribute          string   `json:"attribute"`
	IndexRange         string   `json:"indexRange"`
	SamplingIntervalMs *float64 `json:"samplingIntervalMs"`
	QueueSize          uint32   `json:"queueSize"`
	DiscardOldest      *bool    `json:"discardOldest"`
	Trigger            string   `json:"trigger"`
	DeadbandType       string   `json:"deadbandType"`
	Deadband           float64  `json:"deadband"`
	AggregateFilter    string   `json:"aggregateFilter"`
	AggregateInterval  uint32   `json:"aggregateIntervalMs"`
	TriggeredBy        string   `json:"triggeredBy"`

	Events      string `json:"events"`
	Refresh     *bool  `json:"refresh"`
	EventFields string `json:"eventFields"`
	EventType   string `json:"eventType"`

	QueryFields     string `json:"queryFields"`
	IncludeSubTypes *bool  `json:"includeSubTypes"`

	ObjectID string `json:"objectId"`

	History              string `json:"history"`
	HistoryWindowS       uint32 `json:"historyWindowS"`
	Aggregate            string `json:"aggregate"`
	ProcessingIntervalMs uint32 `json:"processingIntervalMs"`
	MaxValues            uint32 `json:"maxValues"`
}

const (
	modeValue   = "value"
	modeEvents  = "events"
	modeMethod  = "method"
	modeHistory = "history"
	modeQuery   = "query"
	modeFX      = "fx"
)

var attributes = map[string]ua.AttributeID{}

func init() {
	for a := ua.AttributeIDNodeID; a <= ua.AttributeIDAccessLevelEx; a++ {
		attributes[strings.TrimPrefix(a.String(), "AttributeID")] = a
	}
}

// aggregates are the standard aggregate functions of Part 13, by the name a tag gives.
var aggregates = map[string]uint32{
	"Interpolative": id.AggregateFunctionInterpolative, "Average": id.AggregateFunctionAverage,
	"TimeAverage": id.AggregateFunctionTimeAverage, "Total": id.AggregateFunctionTotal,
	"Minimum": id.AggregateFunctionMinimum, "Maximum": id.AggregateFunctionMaximum,
	"MinimumActualTime": id.AggregateFunctionMinimumActualTime, "MaximumActualTime": id.AggregateFunctionMaximumActualTime,
	"Range": id.AggregateFunctionRange, "AnnotationCount": id.AggregateFunctionAnnotationCount,
	"Count": id.AggregateFunctionCount, "NumberOfTransitions": id.AggregateFunctionNumberOfTransitions,
	"Start": id.AggregateFunctionStart, "End": id.AggregateFunctionEnd, "Delta": id.AggregateFunctionDelta,
	"DurationGood": id.AggregateFunctionDurationGood, "DurationBad": id.AggregateFunctionDurationBad,
	"PercentGood": id.AggregateFunctionPercentGood, "PercentBad": id.AggregateFunctionPercentBad,
	"WorstQuality": id.AggregateFunctionWorstQuality, "DurationInStateZero": id.AggregateFunctionDurationInStateZero,
	"DurationInStateNonZero":      id.AggregateFunctionDurationInStateNonZero,
	"StandardDeviationSample":     id.AggregateFunctionStandardDeviationSample,
	"StandardDeviationPopulation": id.AggregateFunctionStandardDeviationPopulation,
	"VarianceSample":              id.AggregateFunctionVarianceSample,
	"VariancePopulation":          id.AggregateFunctionVariancePopulation,
	"StartBound":                  id.AggregateFunctionStartBound, "EndBound": id.AggregateFunctionEndBound,
	"DeltaBounds": id.AggregateFunctionDeltaBounds,
}

// parseOptions reads and checks a point's options; empty is a plain value point.
func parseOptions(raw string) (*tagOptions, error) {
	o := &tagOptions{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), o); err != nil {
			return nil, fmt.Errorf("the point's options: %w", err)
		}
	}
	if o.Mode == "" {
		o.Mode = modeValue
	}
	switch o.Mode {
	case modeValue:
	case modeEvents:
		switch o.Events {
		case "", "conditions", "base", "audit":
		case "fields":
			if len(o.eventFields()) == 0 {
				return nil, fmt.Errorf("events \"fields\" names them (eventFields: Message, Severity, 3:Temperature)")
			}
		default:
			return nil, fmt.Errorf("events %q: conditions, base, audit or fields", o.Events)
		}
		if o.EventType != "" && !nodeIDForm.MatchString(strings.TrimSpace(o.EventType)) {
			return nil, fmt.Errorf("eventType %q is not a node id", o.EventType)
		}
	case modeMethod:
		if !nodeIDForm.MatchString(strings.TrimSpace(o.ObjectID)) {
			return nil, fmt.Errorf("a method point names the object it is called on (objectId, a node id)")
		}
	case modeHistory:
		switch o.History {
		case "", "raw", "modified", "processed", "atTime", "events":
		default:
			return nil, fmt.Errorf("history %q: raw, modified, processed, atTime or events", o.History)
		}
		if o.History == "processed" {
			if _, ok := aggregates[o.Aggregate]; !ok {
				return nil, fmt.Errorf("aggregate %q is not a standard aggregate (Average, Minimum, Maximum, Count, Total…)", o.Aggregate)
			}
		}
	case modeQuery:
		for _, f := range o.queryFields() {
			if _, _, err := queryField(f); err != nil {
				return nil, err
			}
		}
	case modeFX:
	default:
		return nil, fmt.Errorf("mode %q: value, events, method, history, query or fx", o.Mode)
	}
	if o.AggregateFilter != "" && o.AggregateFilter != "none" {
		if _, ok := aggregates[o.AggregateFilter]; !ok {
			return nil, fmt.Errorf("aggregateFilter %q is not a standard aggregate", o.AggregateFilter)
		}
	}
	if o.TriggeredBy != "" && !nodeIDForm.MatchString(strings.TrimSpace(o.TriggeredBy)) {
		return nil, fmt.Errorf("triggeredBy %q is not a node id or browse path", o.TriggeredBy)
	}
	if o.Attribute != "" {
		if _, ok := attributes[o.Attribute]; !ok {
			return nil, fmt.Errorf("attribute %q is not an OPC UA attribute (Value, DisplayName, Description, DataType…)", o.Attribute)
		}
	}
	if o.IndexRange != "" {
		if _, err := ua.ParseNumericRanges(o.IndexRange); err != nil {
			return nil, fmt.Errorf("index range %q: %w", o.IndexRange, err)
		}
	}
	switch o.Trigger {
	case "", "status", "statusValue", "statusValueTimestamp":
	default:
		return nil, fmt.Errorf("trigger %q: status, statusValue or statusValueTimestamp", o.Trigger)
	}
	switch o.DeadbandType {
	case "", "none", "absolute", "percent":
	default:
		return nil, fmt.Errorf("deadband type %q: none, absolute or percent", o.DeadbandType)
	}
	if o.DeadbandType == "percent" && (o.Deadband < 0 || o.Deadband > 100) {
		return nil, fmt.Errorf("a percent deadband is 0-100")
	}
	return o, nil
}

func (o *tagOptions) attribute() ua.AttributeID {
	if a, ok := attributes[o.Attribute]; ok {
		return a
	}
	return ua.AttributeIDValue
}

// filter is the monitored item's data-change filter, or nil for the server's default (status or value).
func (o *tagOptions) filter() *ua.ExtensionObject {
	if a, ok := aggregates[o.AggregateFilter]; ok {
		interval := float64(o.AggregateInterval)
		if interval == 0 {
			interval = 1000
		}
		return ua.NewExtensionObject(&ua.AggregateFilter{StartTime: time.Now().UTC(), AggregateType: ua.NewNumericNodeID(0, a),
			ProcessingInterval: interval, AggregateConfiguration: &ua.AggregateConfiguration{UseServerCapabilitiesDefaults: true}})
	}
	if o.Trigger == "" && (o.DeadbandType == "" || o.DeadbandType == "none") {
		return nil
	}
	trig := ua.DataChangeTriggerStatusValue
	switch o.Trigger {
	case "status":
		trig = ua.DataChangeTriggerStatus
	case "statusValueTimestamp":
		trig = ua.DataChangeTriggerStatusValueTimestamp
	}
	db := ua.DeadbandTypeNone
	switch o.DeadbandType {
	case "absolute":
		db = ua.DeadbandTypeAbsolute
	case "percent":
		db = ua.DeadbandTypePercent
	}
	return opcua.NewDataChangeFilter(trig, db, o.Deadband)
}

func (o *tagOptions) window() time.Duration {
	if o.HistoryWindowS == 0 {
		return time.Hour
	}
	return time.Duration(o.HistoryWindowS) * time.Second
}

func (o *tagOptions) maxValues() uint32 {
	if o.MaxValues == 0 {
		return 1000
	}
	return o.MaxValues
}

// variantOf is a JSON value as a variant of an OPC UA built-in type (a method's argument, a history sample): its text
// parsed as that type, so 3 becomes an Int16 for an Int16 argument and a Double for a Double one.
func variantOf(t ua.TypeID, v any) (*ua.Variant, error) {
	if arr, ok := v.([]any); ok {
		return arrayVariantOf(t, arr)
	}
	switch t {
	case ua.TypeIDNull, ua.TypeIDVariant:
		if f, ok := v.(float64); ok && f == float64(int64(f)) {
			return ua.NewVariant(int64(f))
		}
		return ua.NewVariant(v)
	case ua.TypeIDLocalizedText:
		return ua.NewVariant(ua.NewLocalizedText(fmt.Sprint(v)))
	}
	s := fmt.Sprint(v)
	if f, ok := v.(float64); ok {
		s = strconv.FormatFloat(f, 'f', -1, 64)
	}
	return ua.ParseVariant(s, t)
}

// arrayVariantOf is a one-dimensional array of the type: its elements parsed one by one into a Go slice of their type.
func arrayVariantOf(t ua.TypeID, arr []any) (*ua.Variant, error) {
	if len(arr) == 0 {
		return nil, fmt.Errorf("an empty array has no type to send")
	}
	var out reflect.Value
	for i, e := range arr {
		v, err := variantOf(t, e)
		if err != nil {
			return nil, fmt.Errorf("element %d: %w", i, err)
		}
		x := reflect.ValueOf(v.Value())
		if i == 0 {
			out = reflect.MakeSlice(reflect.SliceOf(x.Type()), 0, len(arr))
		} else if x.Type() != out.Type().Elem() {
			return nil, fmt.Errorf("element %d is not of the first element's type", i)
		}
		out = reflect.Append(out, x)
	}
	return ua.NewVariant(out.Interface())
}

// typeOf is the built-in type of a DataType node id (0 for a structure or other non-built-in type).
func typeOf(dt *ua.NodeID) ua.TypeID {
	if dt == nil || dt.Namespace() != 0 || dt.IntID() > 25 {
		return ua.TypeIDNull
	}
	return ua.TypeID(dt.IntID())
}

// list splits a list option: comma or newline separated, blanks dropped.
func list(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (o *tagOptions) eventFields() []string { return list(o.EventFields) }
func (o *tagOptions) queryFields() []string { return list(o.QueryFields) }

// queryField is one of a query point's fields: a relative path from the node (ns:Name steps, "/" between; empty for
// the node itself) and, after "#", the attribute (Value when left out): "3:Speed", "#BrowseName", "3:Motor/3:Rpm".
func queryField(f string) (*ua.RelativePath, ua.AttributeID, error) {
	path, attr, _ := strings.Cut(f, "#")
	a := ua.AttributeIDValue
	if attr != "" {
		var ok bool
		if a, ok = attributes[attr]; !ok {
			return nil, 0, fmt.Errorf("query field %q: %q is not an attribute", f, attr)
		}
	}
	rp := &ua.RelativePath{}
	if path = strings.Trim(path, "/"); path != "" {
		names, err := browsePath("path=/" + path)
		if err != nil {
			return nil, 0, fmt.Errorf("query field %q: %w", f, err)
		}
		for _, n := range names {
			rp.Elements = append(rp.Elements, &ua.RelativePathElement{ReferenceTypeID: ua.NewNumericNodeID(0, id.HierarchicalReferences),
				IncludeSubtypes: true, TargetName: n})
		}
	}
	return rp, a, nil
}

// Command: how a write acts (driver.Commander). A method point calls its method, an events point sends a condition
// its command (acknowledge, confirm, shelve …) and a history point updates the history, each with the value written;
// a value point's write sets the node's value.
func (*Protocol) Command(it *pb.Item) drv.Command {
	o, err := parseOptions(it.GetOptionsJson())
	if err != nil {
		return drv.NotCommand
	}
	switch o.Mode {
	case modeMethod, modeEvents, modeHistory:
		return drv.Control
	}
	return drv.NotCommand
}

// Command: a PubSub action point calls its Action with the value written (driver.Commander); a field is only read.
func (*PubSub) Command(it *pb.Item) drv.Command {
	if strings.HasPrefix(it.GetAddress(), "action:") {
		return drv.Control
	}
	return drv.NotCommand
}
