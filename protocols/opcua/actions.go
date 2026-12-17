// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-opcua/pubsub"
	"github.com/otfabric/go-opcua/ua"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// An action point calls a PubSub Action (Part 14): the gateway is the Requestor, a publisher the Responder. Its
// address is action:<responder PublisherId>/<DataSetWriterId>/<ActionTargetId>; a write is the request's input fields
// (a JSON object by field name, or an array in order), the response (its status and output fields) is the point's
// value. The request's and response's fields come from the Responder's ActionMetaData (discovered), or from
// requestFields and responseFields.
var actionAddress = regexp.MustCompile(`^action:([^/]+)/(` + u16 + `)/(` + u16 + `)$`)

const u16 = `6553[0-5]|655[0-2]\d|65[0-4]\d{2}|6[0-4]\d{3}|[1-5]\d{4}|\d{1,4}`

// actionOptions are an action point's own options.
type actionOptions struct {
	// RequestAddress: where requests go (a broker's request queue; on UDP the Responder's address).
	RequestAddress string `json:"requestAddress"`
	// ResponseAddress: where responses come (blank: the action-response topic, or this connection's address).
	ResponseAddress string `json:"responseAddress"`
	// MetaDataAddress: on a broker, where the Responder announces its ActionMetaData.
	MetaDataAddress string `json:"metaDataAddress"`
	// RequestFields: the request's fields when they cannot be discovered, "A:Int32, B:Double".
	RequestFields    string `json:"requestFields"`
	ResponseFields   string `json:"responseFields"`
	TimeoutMs        uint32 `json:"timeoutMs"`
	ResendIntervalMs uint32 `json:"resendIntervalMs"`
}

var builtInTypes = map[string]ua.TypeID{
	"Boolean": ua.TypeIDBoolean, "SByte": ua.TypeIDSByte, "Byte": ua.TypeIDByte, "Int16": ua.TypeIDInt16,
	"UInt16": ua.TypeIDUint16, "Int32": ua.TypeIDInt32, "UInt32": ua.TypeIDUint32, "Int64": ua.TypeIDInt64,
	"UInt64": ua.TypeIDUint64, "Float": ua.TypeIDFloat, "Double": ua.TypeIDDouble, "String": ua.TypeIDString,
	"DateTime": ua.TypeIDDateTime, "Guid": ua.TypeIDGUID, "ByteString": ua.TypeIDByteString,
}

type actionPoint struct {
	responder      string
	writer, target uint16
	opts           actionOptions
	fields, out    []pubsub.Field
}

func parseAction(it *pb.Item) (*actionPoint, error) {
	m := actionAddress.FindStringSubmatch(strings.TrimSpace(it.GetAddress()))
	if m == nil {
		return nil, fmt.Errorf("%q is not an action (action:<responder>/<DataSetWriterId>/<ActionTargetId>)", it.GetAddress())
	}
	w, _ := strconv.Atoi(m[2])
	t, _ := strconv.Atoi(m[3])
	a := &actionPoint{responder: m[1], writer: uint16(w), target: uint16(t)}
	if s := strings.TrimSpace(it.GetOptionsJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &a.opts); err != nil {
			return nil, fmt.Errorf("the action's options: %w", err)
		}
	}
	var err error
	if a.fields, err = actionFields(a.opts.RequestFields); err != nil {
		return nil, err
	}
	if a.out, err = actionFields(a.opts.ResponseFields); err != nil {
		return nil, err
	}
	return a, nil
}

// actionFields reads "A:Int32, B:Double" (the request's or response's fields when they are not discovered).
func actionFields(s string) ([]pubsub.Field, error) {
	var out []pubsub.Field
	for _, f := range list(s) {
		name, typ, _ := strings.Cut(f, ":")
		tid, ok := builtInTypes[strings.TrimSpace(typ)]
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("action field %q: name:Type (Int32, Double, String, Boolean…)", f)
		}
		out = append(out, pubsub.Field{Name: strings.TrimSpace(name), Type: tid})
	}
	return out, nil
}

// publisherOf is a PublisherId as the address gives it: a number, or text.
func publisherOf(s string) any {
	if n, err := strconv.ParseUint(s, 10, 64); err == nil {
		switch {
		case n <= 0xFFFF:
			return uint16(n)
		case n <= 0xFFFFFFFF:
			return uint32(n)
		}
		return n
	}
	return s
}

func (a *actionPoint) actionTarget() pubsub.ActionTarget {
	t := pubsub.ActionTarget{Connection: "gateway", PublisherID: publisherOf(a.responder), DataSetWriterID: a.writer,
		ActionTargetID: a.target, RequestAddress: a.opts.RequestAddress, ResponseAddress: a.opts.ResponseAddress,
		MetaDataAddress: a.opts.MetaDataAddress, Timeout: 10 * time.Second}
	if a.opts.TimeoutMs > 0 {
		t.Timeout = time.Duration(a.opts.TimeoutMs) * time.Millisecond
	}
	if a.opts.ResendIntervalMs > 0 {
		t.ResendInterval = time.Duration(a.opts.ResendIntervalMs) * time.Millisecond
	}
	if len(a.fields) > 0 {
		t.RequestMetaData = pubsub.MetaData("Request", a.fields...)
	}
	if len(a.out) > 0 {
		t.ResponseMetaData = pubsub.MetaData("Response", a.out...)
	}
	return t
}

// actions keeps each action point's discovered metadata.
type actions struct {
	mu   sync.Mutex
	meta map[string]*pubsub.ActionMetaData
}

// call sends the request and keeps the response as the point's value.
func (c *pubsubConn) call(ctx context.Context, it *pb.Item, v any) error {
	a, err := parseAction(it)
	if err != nil {
		return err
	}
	t := a.actionTarget()
	key := localKey(it)
	if t.RequestMetaData == nil || t.ResponseMetaData == nil {
		c.actions.mu.Lock()
		md := c.actions.meta[key]
		c.actions.mu.Unlock()
		if md == nil {
			dctx, cancel := context.WithTimeout(ctx, min(t.Timeout, 5*time.Second))
			md, err = c.ps.DiscoverAction(dctx, t)
			cancel()
			if err != nil {
				return fmt.Errorf("the action's request fields: not discovered (%v); name them in requestFields", err)
			}
			c.actions.mu.Lock()
			c.actions.meta[key] = md
			c.actions.mu.Unlock()
		}
		if t.RequestMetaData == nil {
			t.RequestMetaData = md.Request
		}
		if t.ResponseMetaData == nil {
			t.ResponseMetaData = md.Response
		}
	}
	var names []string
	var types []ua.TypeID
	for _, f := range t.RequestMetaData.Fields {
		names = append(names, f.Name)
		types = append(types, ua.TypeID(f.BuiltInType))
	}
	var in []any
	switch x := v.(type) {
	case []any:
		in = x
	case map[string]any:
		for _, n := range names {
			val, ok := x[n]
			if !ok {
				return fmt.Errorf("the request has no %q (it takes %s)", n, strings.Join(names, ", "))
			}
			in = append(in, val)
		}
	case nil:
	default:
		in = []any{x}
	}
	if len(in) != len(names) {
		return fmt.Errorf("the action takes %d input(s) (%s), not %d", len(names), strings.Join(names, ", "), len(in))
	}
	vars := make([]*ua.Variant, len(in))
	for i, x := range in {
		if vars[i], err = variantOf(types[i], x); err != nil {
			return fmt.Errorf("%s: %w", names[i], err)
		}
	}
	res, err := c.ps.CallAction(ctx, t, vars)
	if err != nil {
		return err
	}
	out := map[string]any{"status": uint32(res.Status)}
	outputs := map[string]any{}
	for i, o := range res.Outputs {
		name := fmt.Sprintf("Field%d", i)
		if t.ResponseMetaData != nil && i < len(t.ResponseMetaData.Fields) {
			name = t.ResponseMetaData.Fields[i].Name
		}
		outputs[name] = variantJSON(o)
	}
	out["outputs"] = outputs
	c.local.set(key, drv.ToValue(it.GetItemId(), out, time.Now().UnixMilli()))
	if quality(res.Status) == drv.QualityBad {
		return res.Status
	}
	return nil
}
