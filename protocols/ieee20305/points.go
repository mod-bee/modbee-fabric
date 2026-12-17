// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	sep "github.com/otfabric/go-ieee20305"
	"github.com/otfabric/go-ieee20305/agent"
)

// A point's address:
//
//	der/<element>, der/default/<element>    the DER control in force (the active control of lowest primacy that sets it, else the default), or the default's
//	<set>/active, <set>/event               whether an event of the set (der, drlc, pricing, message) is active, and its description (else mRID)
//	drlc/<element>, pricing/price, pricing/<element>, message/text   the active EndDeviceControl's, TimeTariffInterval's and TextMessage's
//	device/lfdi, device/sfdi, device/registered, device/polls        this device as the server knows it
//	der/status|settings|capability|availability/<element>            written: a PUT of the DER's resource with every element written so far
//	mirror/<reading>                        written: a reading of the MirrorUsagePoint, posted at its post rate
type kind int

const (
	kindControl kind = iota
	kindDefault
	kindActive
	kindEvent
	kindField
	kindPrice
	kindText
	kindIdentity
	kindRegistered
	kindPolls
	kindDER
	kindMirror
)

type derResource string

const (
	derStatus       derResource = "status"
	derSettings     derResource = "settings"
	derCapability   derResource = "capability"
	derAvailability derResource = "availability"
)

// fresh is a new document of a DER resource.
func (r derResource) fresh() any {
	switch r {
	case derStatus:
		return &sep.DERStatus{}
	case derSettings:
		return &sep.DERSettings{}
	case derCapability:
		return &sep.DERCapability{}
	}
	return &sep.DERAvailability{}
}

var sets = map[string]agent.FunctionSet{"der": agent.DER, "drlc": agent.DRLC, "pricing": agent.Pricing, "message": agent.Messaging}

type point struct {
	kind     kind
	set      string
	element  string
	resource derResource
}

func (p point) address() string {
	switch p.kind {
	case kindControl:
		return "der/" + p.element
	case kindDefault:
		return "der/default/" + p.element
	case kindActive:
		return p.set + "/active"
	case kindEvent:
		return p.set + "/event"
	case kindField:
		return p.set + "/" + p.element
	case kindPrice:
		return "pricing/price"
	case kindText:
		return "message/text"
	case kindIdentity, kindRegistered, kindPolls:
		return "device/" + p.element
	case kindDER:
		return "der/" + string(p.resource) + "/" + p.element
	}
	return "mirror/" + p.element
}

var (
	controlElements = append(fieldsOf(reflect.TypeFor[sep.DERControlBase]()), "opModImpLimW", "opModExpLimW", "opModGenLimW", "opModLoadLimW", "opModStorageTargetW")
	drlcElements    = fieldsOf(reflect.TypeFor[sep.EndDeviceControl]())
	pricingElements = fieldsOf(reflect.TypeFor[sep.TimeTariffInterval]())
	// The elements of the DER's resources a device reports; the resource's own times are set by the gateway.
	derElements = map[derResource][]string{
		derStatus:       without(fieldsOf(reflect.TypeFor[sep.DERStatus]()), "readingTime"),
		derSettings:     without(fieldsOf(reflect.TypeFor[sep.DERSettings]()), "updatedTime"),
		derCapability:   fieldsOf(reflect.TypeFor[sep.DERCapability]()),
		derAvailability: without(fieldsOf(reflect.TypeFor[sep.DERAvailability]()), "readingTime"),
	}
)

func without(xs []string, drop ...string) []string {
	return slices.DeleteFunc(xs, func(x string) bool { return slices.Contains(drop, x) || x == "subscribable" || x == "pollRate" })
}

func parse(a string) (point, error) {
	s := strings.Split(strings.TrimSpace(a), "/")
	bad := fmt.Errorf("%q is not an IEEE 2030.5 address (der/opModExpLimW, der/default/opModExpLimW, der/active, drlc/event, pricing/price, message/text, device/sfdi, der/status/genConnectStatus, mirror/power)", a)
	known := func(list []string, e string) (string, error) {
		if slices.Contains(list, e) {
			return e, nil
		}
		return "", fmt.Errorf("%q is not an element here (%s…)", e, strings.Join(list[:min(6, len(list))], ", "))
	}
	switch {
	case len(s) == 2 && (s[1] == "active" || s[1] == "event") && slices.Contains([]string{"der", "drlc", "pricing", "message"}, s[0]):
		if s[1] == "active" {
			return point{kind: kindActive, set: s[0]}, nil
		}
		return point{kind: kindEvent, set: s[0]}, nil
	case len(s) == 2 && s[0] == "der":
		e, err := known(controlElements, s[1])
		return point{kind: kindControl, set: "der", element: e}, err
	case len(s) == 3 && s[0] == "der" && s[1] == "default":
		e, err := known(controlElements, s[2])
		return point{kind: kindDefault, set: "der", element: e}, err
	case len(s) == 3 && s[0] == "der":
		r := derResource(s[1])
		list, ok := derElements[r]
		if !ok {
			return point{}, bad
		}
		e, err := known(list, s[2])
		return point{kind: kindDER, resource: r, element: e}, err
	case len(s) == 2 && s[0] == "drlc":
		e, err := known(drlcElements, s[1])
		return point{kind: kindField, set: "drlc", element: e}, err
	case len(s) == 2 && s[0] == "pricing" && s[1] == "price":
		return point{kind: kindPrice, set: "pricing"}, nil
	case len(s) == 2 && s[0] == "pricing":
		e, err := known(pricingElements, s[1])
		return point{kind: kindField, set: "pricing", element: e}, err
	case len(s) == 2 && s[0] == "message" && s[1] == "text":
		return point{kind: kindText, set: "message"}, nil
	case len(s) == 2 && s[0] == "device":
		switch s[1] {
		case "lfdi", "sfdi":
			return point{kind: kindIdentity, element: s[1]}, nil
		case "registered":
			return point{kind: kindRegistered, element: s[1]}, nil
		case "polls":
			return point{kind: kindPolls, element: s[1]}, nil
		}
	case len(s) == 2 && s[0] == "mirror":
		if _, ok := readings[s[1]]; ok {
			return point{kind: kindMirror, element: s[1]}, nil
		}
		return point{}, fmt.Errorf("%q is not a mirror reading (%s)", s[1], strings.Join(readingNames, ", "))
	}
	return point{}, bad
}

// base is the DERControlBase of a control or a default control (of IEEE 2030.5, or of a profile's).
func base(v any) any {
	r := reflect.ValueOf(v)
	for r.Kind() == reflect.Pointer {
		if r.IsNil() {
			return nil
		}
		r = r.Elem()
	}
	if r.Kind() != reflect.Struct {
		return nil
	}
	if b := r.FieldByName("DERControlBase"); b.IsValid() {
		return b.Addr().Interface()
	}
	return nil
}

// eventName is an event's description, else its mRID.
func eventName(v any) string {
	if d, ok := get(v, "description"); ok && d != "" {
		return fmt.Sprint(d)
	}
	if m, ok := get(v, "mRID"); ok {
		return fmt.Sprint(m)
	}
	return ""
}

func (x *conn) value(it *pb.Item, p point, ts int64) *pb.Value {
	id := it.GetItemId()
	bad := drv.Bad(id, drv.QualityBad, ts)
	switch p.kind {
	case kindIdentity:
		if p.element == "lfdi" {
			return drv.ToValue(id, x.id.LFDI.String(), ts)
		}
		return drv.ToValue(id, fmt.Sprint(uint64(x.id.SFDI)), ts)
	case kindRegistered:
		return drv.ToValue(id, x.a.State().EndDevice != nil, ts)
	case kindPolls:
		return as(it, float64(x.a.State().Polls), ts)
	case kindDER, kindMirror:
		x.mu.Lock()
		defer x.mu.Unlock()
		if p.kind == kindMirror {
			if v, ok := x.mirror[p.element]; ok {
				return as(it, v, ts)
			}
		} else if v, ok := x.der[p.resource][p.element]; ok {
			return as(it, v, ts)
		}
		return bad
	case kindDefault:
		x.mu.Lock()
		d := x.defaults
		x.mu.Unlock()
		if v, ok := get(base(d), p.element); ok {
			return as(it, v, ts)
		}
		return bad
	}
	active := x.a.Active(sets[p.set])
	switch p.kind {
	case kindActive:
		return drv.ToValue(id, len(active) > 0, ts)
	case kindEvent:
		name := ""
		if len(active) > 0 {
			name = eventName(active[0])
		}
		return drv.ToValue(id, name, ts)
	case kindControl:
		for _, c := range active {
			if v, ok := get(base(c), p.element); ok {
				return as(it, v, ts)
			}
		}
		x.mu.Lock()
		d := x.defaults
		x.mu.Unlock()
		if v, ok := get(base(d), p.element); ok {
			return as(it, v, ts)
		}
	case kindField:
		if len(active) > 0 {
			if v, ok := get(active[0], p.element); ok {
				return as(it, v, ts)
			}
		}
	case kindPrice:
		if len(active) > 0 {
			if tti, ok := interval(active[0]); ok {
				x.mu.Lock()
				v, ok := x.prices[deref(tti.Href)]
				x.mu.Unlock()
				if ok {
					return as(it, v, ts)
				}
			}
		}
	case kindText:
		if len(active) > 0 {
			if m, ok := active[0].(*sep.TextMessage); ok {
				return drv.ToValue(id, m.TextMessage, ts)
			}
		}
	}
	return bad
}

// as is a plain value in the point's wire type: a structure of one element is that element.
func as(it *pb.Item, v any, ts int64) *pb.Value {
	id := it.GetItemId()
	if m, ok := v.(map[string]any); ok && len(m) == 1 && it.GetWireType() != pb.WireType_JSON {
		for _, one := range m {
			v = one
		}
	}
	switch it.GetWireType() {
	case pb.WireType_JSON:
		b, _ := json.Marshal(v)
		return drv.ToValue(id, string(b), ts)
	case pb.WireType_STRING:
		if s, ok := v.(string); ok {
			return drv.ToValue(id, s, ts)
		}
		b, _ := json.Marshal(v)
		return drv.ToValue(id, string(b), ts)
	case pb.WireType_BOOL:
		switch b := v.(type) {
		case bool:
			return drv.ToValue(id, b, ts)
		case float64:
			return drv.ToValue(id, b != 0, ts)
		}
		return drv.Bad(id, drv.QualityBad, ts)
	}
	switch n := v.(type) {
	case float64:
		return drv.ToValue(id, n, ts)
	case bool:
		if n {
			return drv.ToValue(id, 1.0, ts)
		}
		return drv.ToValue(id, 0.0, ts)
	}
	return drv.Bad(id, drv.QualityBad, ts)
}

func (x *conn) Read(_ context.Context, items []*pb.Item) ([]*pb.Value, error) {
	x.mu.Lock()
	err := x.lastErr
	x.mu.Unlock()
	if err != nil {
		return nil, err
	}
	ts := time.Now().UnixMilli()
	out := make([]*pb.Value, len(items))
	for i, it := range items {
		p, err := parse(it.GetAddress())
		if err != nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, ts)
			continue
		}
		out[i] = x.value(it, p, ts)
	}
	return out, nil
}

func (x *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	puts := map[derResource]bool{}
	for i, w := range items {
		st := &pb.WriteStatus{ItemId: w.GetItem().GetItemId()}
		out[i] = st
		p, err := parse(w.GetItem().GetAddress())
		if err == nil && p.kind != kindDER && p.kind != kindMirror {
			err = errors.New("this point is read from the server, not written")
		}
		var v any
		if err == nil {
			v, err = drv.FromValue(w.GetValue())
		}
		if err == nil && p.kind == kindMirror {
			var n float64
			if n, err = number(v); err == nil {
				x.mu.Lock()
				x.mirror[p.element] = n
				x.mu.Unlock()
				st.Ok = true
			}
		}
		if err == nil && p.kind == kindDER {
			// Checked on a document of its own before it is kept.
			if err = set(p.resource.fresh(), p.element, v, time.Now()); err == nil {
				x.mu.Lock()
				if x.der[p.resource] == nil {
					x.der[p.resource] = map[string]any{}
				}
				x.der[p.resource][p.element] = v
				x.mu.Unlock()
				puts[p.resource] = true
			}
		}
		if err != nil {
			st.Error = err.Error()
		}
	}
	for r := range puts {
		err := x.put(ctx, r)
		for i, w := range items {
			if p, perr := parse(w.GetItem().GetAddress()); perr == nil && p.kind == kindDER && p.resource == r && out[i].Error == "" {
				if err != nil {
					out[i].Error = err.Error()
				} else {
					out[i].Ok = true
				}
			}
		}
	}
	return out, nil
}

// put sends a DER resource with every element written so far to the first DER of the device's EndDevice.
func (x *conn) put(ctx context.Context, r derResource) error {
	ed := x.a.State().EndDevice
	if ed == nil || ed.DERListLink == nil {
		return errors.New("the server gives this device no DER list")
	}
	var list sep.DERList
	if err := x.c.Get(ctx, ed.DERListLink.Href, &list); err != nil {
		return fmt.Errorf("the device's DER list: %w", err)
	}
	if len(list.DER) == 0 {
		// A server that leaves the DER to its device: the device's own, made once.
		if _, err := x.c.Post(ctx, ed.DERListLink.Href, &sep.DER{}); err != nil {
			return fmt.Errorf("the server lists no DER for this device, and refused one: %w", err)
		}
		if err := x.c.Get(ctx, ed.DERListLink.Href, &list); err != nil || len(list.DER) == 0 {
			return fmt.Errorf("the server lists no DER for this device (%v)", err)
		}
	}
	d := list.DER[0]
	var href string
	switch r {
	case derStatus:
		if d.DERStatusLink != nil {
			href = d.DERStatusLink.Href
		}
	case derSettings:
		if d.DERSettingsLink != nil {
			href = d.DERSettingsLink.Href
		}
	case derCapability:
		if d.DERCapabilityLink != nil {
			href = d.DERCapabilityLink.Href
		}
	case derAvailability:
		if d.DERAvailabilityLink != nil {
			href = d.DERAvailabilityLink.Href
		}
	}
	if href == "" {
		return fmt.Errorf("the device's DER has no %s link", r)
	}
	doc := r.fresh()
	now := time.Now()
	x.mu.Lock()
	for e, v := range x.der[r] {
		_ = set(doc, e, v, now)
	}
	x.mu.Unlock()
	for _, t := range []string{"readingTime", "updatedTime"} {
		if _, ok := field(reflect.ValueOf(doc), t); ok {
			_ = set(doc, t, float64(now.Unix()), now)
		}
	}
	if err := x.c.Put(ctx, href, doc); err != nil {
		return fmt.Errorf("PUT %s: %w", href, err)
	}
	return nil
}
