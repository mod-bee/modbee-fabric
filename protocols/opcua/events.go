// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/otfabric/go-opcua"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An events point is a node's event notifier (the Server object, i=2253, notifies every event of the server). Each
// event is one JSON value: with events "conditions" (the default) the alarms and conditions of Part 9 — their states,
// and the conditionId and eventId a command names; "base" any event's base fields; "audit" the audit events of the
// condition methods (who acknowledged what).

var baseEventFields = []string{"EventId", "EventType", "SourceNode", "SourceName", "Time", "ReceiveTime", "Message", "Severity"}

// eventFilter is the filter of an events point: its kind's fields, or the fields it names ("fields") of its event type,
// only events of that type when it names one.
func eventFilter(o *tagOptions) *ua.EventFilter {
	switch o.Events {
	case "fields":
		typ := ua.NewNumericNodeID(0, id.BaseEventType)
		if t, err := ua.ParseNodeID(o.EventType); err == nil && o.EventType != "" {
			typ = t
		}
		b := ua.NewEventFilter().TypeDefinition(typ).SelectPaths(o.eventFields()...)
		if o.EventType != "" {
			b.Where(&ua.ContentFilterElement{FilterOperator: ua.FilterOperatorOfType,
				FilterOperands: []*ua.ExtensionObject{ua.NewExtensionObject(&ua.LiteralOperand{Value: ua.MustVariant(typ)})}})
		}
		return b.Build()
	case "base":
		b := ua.NewEventFilter().TypeDefinition(ua.NewNumericNodeID(0, id.BaseEventType))
		return b.SelectPaths(baseEventFields...).Build()
	case "audit":
		return opcua.NewAuditConditionEventFilter()
	}
	return opcua.NewConditionEventFilter()
}

func nodeText(n *ua.NodeID) any {
	if n == nil {
		return nil
	}
	return n.String()
}

func optTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// eventJSON is an event as the point's value; nil for one that is not reported (a condition refresh's start and end).
func eventJSON(o *tagOptions, ev *ua.EventFieldList) (map[string]any, time.Time) {
	switch o.Events {
	case "fields":
		out := map[string]any{}
		var t time.Time
		for i, f := range o.eventFields() {
			if i >= len(ev.EventFields) || ev.EventFields[i] == nil || ev.EventFields[i].Value() == nil {
				out[f] = nil
				continue
			}
			v := ev.EventFields[i].Value()
			if tt, ok := v.(time.Time); ok && f == "Time" {
				t = tt
			}
			if b, ok := v.([]byte); ok {
				v = base64.StdEncoding.EncodeToString(b)
			}
			out[f] = goValue(v)
		}
		return out, t
	case "base":
		out := map[string]any{}
		var t time.Time
		for i, f := range baseEventFields {
			if i >= len(ev.EventFields) || ev.EventFields[i] == nil || ev.EventFields[i].Value() == nil {
				continue
			}
			v := ev.EventFields[i].Value()
			if tt, ok := v.(time.Time); ok && f == "Time" {
				t = tt
			}
			if b, ok := v.([]byte); ok {
				v = base64.StdEncoding.EncodeToString(b)
			}
			out[lowerFirst(f)] = goValue(v)
		}
		return out, t
	case "audit":
		a, err := opcua.ParseAuditConditionEvent(ev)
		if err != nil {
			return nil, time.Time{}
		}
		out := map[string]any{
			"eventId": base64.StdEncoding.EncodeToString(a.EventID), "eventType": nodeText(a.EventType),
			"sourceNode": nodeText(a.SourceNode), "sourceName": a.SourceName, "time": optTime(a.Time), "message": a.Message,
			"actionTime": optTime(a.ActionTimeStamp), "status": a.Status, "serverId": a.ServerID,
			"clientAuditEntryId": a.ClientAuditEntryID, "clientUserId": a.ClientUserID, "methodId": nodeText(a.MethodID),
		}
		var args []any
		for _, v := range a.InputArguments {
			if v != nil {
				args = append(args, goValue(v.Value()))
			}
		}
		out["inputArguments"] = args
		if a.ConditionEventID != nil {
			out["conditionEventId"] = base64.StdEncoding.EncodeToString(a.ConditionEventID)
		}
		if a.Comment != nil {
			out["comment"] = a.Comment.Text
		}
		if a.SelectedResponse != nil {
			out["selectedResponse"] = *a.SelectedResponse
		}
		if a.ShelvingTime != nil {
			out["shelvingTimeMs"] = a.ShelvingTime.Milliseconds()
		}
		return out, a.Time
	}
	e, err := opcua.ParseConditionEvent(ev)
	if err != nil || e.IsRefreshStart() || e.IsRefreshEnd() {
		return nil, time.Time{}
	}
	out := map[string]any{
		"conditionId": nodeText(e.ConditionID), "eventId": base64.StdEncoding.EncodeToString(e.EventID),
		"eventType": nodeText(e.EventType), "sourceNode": nodeText(e.SourceNode), "sourceName": e.SourceName,
		"time": optTime(e.Time), "message": e.Message, "severity": e.Severity, "conditionName": e.ConditionName,
		"conditionClassId": nodeText(e.ConditionClassID), "branchId": nodeText(e.BranchID), "retain": e.Retain,
		"enabled": e.Enabled, "clientUserId": e.ClientUserID,
	}
	put := func(k string, v any) {
		switch x := v.(type) {
		case *bool:
			if x != nil {
				out[k] = *x
			}
		case *uint16:
			if x != nil {
				out[k] = *x
			}
		case *int16:
			if x != nil {
				out[k] = *x
			}
		case *int32:
			if x != nil {
				out[k] = *x
			}
		case *ua.LocalizedText:
			if x != nil {
				out[k] = x.Text
			}
		case *ua.StatusCode:
			if x != nil {
				out[k] = uint32(*x)
			}
		case *ua.NodeID:
			if x != nil {
				out[k] = x.String()
			}
		}
	}
	put("quality", e.Quality)
	put("lastSeverity", e.LastSeverity)
	put("comment", e.Comment)
	put("acked", e.Acked)
	put("confirmed", e.Confirmed)
	put("active", e.Active)
	put("suppressedOrShelved", e.SuppressedOrShelved)
	put("shelvingState", e.ShelvingState)
	put("suppressed", e.Suppressed)
	put("outOfService", e.OutOfService)
	put("silenced", e.Silenced)
	put("latched", e.Latched)
	put("dialogActive", e.DialogActive)
	put("prompt", e.Prompt)
	put("lastResponse", e.LastResponse)
	put("audibleEnabled", e.AudibleEnabled)
	put("reAlarmRepeatCount", e.ReAlarmRepeatCount)
	put("firstInGroup", e.FirstInGroup)
	return out, e.Time
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return string(s[0]|0x20) + s[1:]
}

// eventValue is an event as the point's value, timestamped by the event's own time.
func eventValue(itemID uint32, o *tagOptions, ev *ua.EventFieldList) *pb.Value {
	m, t := eventJSON(o, ev)
	if m == nil {
		return nil
	}
	if t.IsZero() {
		t = time.Now()
	}
	return drv.ToValue(itemID, m, t.UnixMilli())
}

// conditionCommand runs a command written to an events point, a JSON object:
//
//	{"action":"acknowledge","conditionId":"ns=2;s=Tank.LevelAlarm","eventId":"<base64>","comment":"seen"}
//
// The actions are those of Part 9: acknowledge, confirm, addComment (with the eventId); enable, disable; timedShelve
// (shelvingTimeMs), oneShotShelve, unshelve; suppress, unsuppress, removeFromService, placeInService, silence, reset;
// respond (selectedResponse) of a dialog; groupMemberships (the alarm groups, as the point's next value); refresh
// (the server sends every retained condition again). A comment goes with the action where Part 9 takes one.
func (c *conn) conditionCommand(ctx context.Context, it *pb.Item, o *tagOptions, v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return refused("an events point takes a command: {\"action\":\"acknowledge\",\"conditionId\":…,\"eventId\":…}")
	}
	action, _ := m["action"].(string)
	comment, _ := m["comment"].(string)
	if action == "refresh" {
		return c.refreshConditions(ctx)
	}
	cid, err := c.nodeIDOf(ctx, m["conditionId"])
	if err != nil {
		return refused("the command's conditionId: %v", err)
	}
	eventID := func() ([]byte, error) {
		s, _ := m["eventId"].(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(b) == 0 {
			return nil, refused("%s names the event it answers (eventId, as the event gave it)", action)
		}
		return b, nil
	}
	withComment := func(plain func(context.Context, *ua.NodeID) error, commented func(context.Context, *ua.NodeID, string) error) error {
		if comment != "" {
			return commented(ctx, cid, comment)
		}
		return plain(ctx, cid)
	}
	switch action {
	case "acknowledge", "confirm", "addComment":
		ev, err := eventID()
		if err != nil {
			return err
		}
		switch action {
		case "acknowledge":
			return c.c.Acknowledge(ctx, cid, ev, comment)
		case "confirm":
			return c.c.Confirm(ctx, cid, ev, comment)
		}
		return c.c.AddComment(ctx, cid, ev, comment)
	case "enable":
		return c.c.EnableCondition(ctx, cid)
	case "disable":
		return c.c.DisableCondition(ctx, cid)
	case "timedShelve":
		ms, _ := m["shelvingTimeMs"].(float64)
		if ms <= 0 {
			return refused("timedShelve takes shelvingTimeMs")
		}
		d := time.Duration(ms) * time.Millisecond
		if comment != "" {
			return c.c.TimedShelve2(ctx, cid, d, comment)
		}
		return c.c.TimedShelve(ctx, cid, d)
	case "oneShotShelve":
		return withComment(c.c.OneShotShelve, c.c.OneShotShelve2)
	case "unshelve":
		return withComment(c.c.Unshelve, c.c.Unshelve2)
	case "suppress":
		return withComment(c.c.Suppress, c.c.Suppress2)
	case "unsuppress":
		return withComment(c.c.Unsuppress, c.c.Unsuppress2)
	case "removeFromService":
		return withComment(c.c.RemoveFromService, c.c.RemoveFromService2)
	case "placeInService":
		return withComment(c.c.PlaceInService, c.c.PlaceInService2)
	case "silence":
		return c.c.Silence(ctx, cid)
	case "reset":
		return withComment(c.c.Reset, c.c.Reset2)
	case "respond":
		r, ok := m["selectedResponse"].(float64)
		if !ok {
			return refused("respond takes selectedResponse")
		}
		if comment != "" {
			return c.c.Respond2(ctx, cid, int32(r), comment)
		}
		return c.c.Respond(ctx, cid, int32(r))
	case "groupMemberships":
		groups, err := c.c.GetGroupMemberships(ctx, cid)
		if err != nil {
			return err
		}
		ids := make([]string, len(groups))
		for i, g := range groups {
			ids[i] = g.String()
		}
		c.local.set(localKey(it), drv.ToValue(it.GetItemId(), map[string]any{"conditionId": cid.String(), "groups": ids}, time.Now().UnixMilli()))
		return nil
	}
	return refused("action %q: acknowledge, confirm, addComment, enable, disable, timedShelve, oneShotShelve, unshelve, "+
		"suppress, unsuppress, removeFromService, placeInService, silence, reset, respond, groupMemberships or refresh", action)
}

// nodeIDOf is a node id given in a command (text, as an event reported it).
func (c *conn) nodeIDOf(ctx context.Context, v any) (*ua.NodeID, error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil, fmt.Errorf("missing")
	}
	return c.nodeID(ctx, s)
}
