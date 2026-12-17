// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"context"
	"reflect"
	"strings"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	sep "github.com/otfabric/go-ieee20305"
)

// Browse lists the client's points as folders of its function sets: the DER program's control, default control and
// the DER's own resources, demand response, pricing, messaging, this device, and the mirror readings. Each element is
// read from the library's resource types, so the list is the resources' own.
func (x *conn) Browse(_ context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	for _, n := range browseLevel(strings.Trim(req.GetFrom(), "/")) {
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

func browseLevel(from string) []*pb.BrowseNode {
	folder := func(address, name string) *pb.BrowseNode {
		return &pb.BrowseNode{Address: address, Name: name, Parent: from, HasChildren: true}
	}
	leaf := func(address, name string, w pb.WireType, writable bool) *pb.BrowseNode {
		return &pb.BrowseNode{Address: address, Name: name, Parent: from, Readable: true, Writable: writable, WireType: w, Count: 1}
	}
	elements := func(prefix string, t reflect.Type, names []string, writable bool) []*pb.BrowseNode {
		out := make([]*pb.BrowseNode, 0, len(names))
		for _, e := range names {
			out = append(out, leaf(prefix+e, e, elementWire(t, e), writable))
		}
		return out
	}
	events := func(set string) []*pb.BrowseNode {
		return []*pb.BrowseNode{leaf(set+"/active", "active", pb.WireType_BOOL, false), leaf(set+"/event", "event", pb.WireType_STRING, false)}
	}
	control := reflect.TypeFor[sep.DERControlBase]()
	switch from {
	case "":
		return []*pb.BrowseNode{
			folder("der", "der"), folder("drlc", "drlc"),
			folder("pricing", "pricing"), folder("message", "message"),
			folder("device", "device"), folder("mirror", "mirror"),
		}
	case "der":
		out := events("der")
		out = append(out, folder("der/default", "default"))
		for _, r := range []derResource{derStatus, derSettings, derCapability, derAvailability} {
			out = append(out, folder("der/"+string(r), string(r)))
		}
		return append(out, elements("der/", control, controlElements, false)...)
	case "der/default":
		return elements("der/default/", control, controlElements, false)
	case "drlc":
		return append(events("drlc"), elements("drlc/", reflect.TypeFor[sep.EndDeviceControl](), drlcElements, false)...)
	case "pricing":
		out := append(events("pricing"), leaf("pricing/price", "price", pb.WireType_FLOAT64, false))
		return append(out, elements("pricing/", reflect.TypeFor[sep.TimeTariffInterval](), pricingElements, false)...)
	case "message":
		return append(events("message"), leaf("message/text", "text", pb.WireType_STRING, false))
	case "device":
		return []*pb.BrowseNode{leaf("device/lfdi", "lfdi", pb.WireType_STRING, false), leaf("device/sfdi", "sfdi", pb.WireType_STRING, false),
			leaf("device/registered", "registered", pb.WireType_BOOL, false), leaf("device/polls", "polls", pb.WireType_INT64, false)}
	case "mirror":
		out := make([]*pb.BrowseNode, 0, len(readingNames))
		for _, r := range readingNames {
			out = append(out, leaf("mirror/"+r, r, pb.WireType_FLOAT64, true))
		}
		return out
	}
	if r, ok := strings.CutPrefix(from, "der/"); ok {
		if names, ok := derElements[derResource(r)]; ok {
			return elements(from+"/", reflect.TypeOf(derResource(r).fresh()), names, true)
		}
	}
	return nil
}

// elementWire is how an element of a resource type reads: a number (a value with its multiplier, a percentage, a
// whole number), a yes/no, a text (a hex identifier, a link), or JSON for one with parts of its own.
func elementWire(t reflect.Type, name string) pb.WireType {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	f, ok := field(reflect.New(t).Elem(), name)
	if !ok {
		// A profile's own control element (CSIP-AUS's limits) is a power, a value with its multiplier.
		if t == reflect.TypeFor[sep.DERControlBase]() && strings.HasPrefix(name, "opMod") && strings.HasSuffix(name, "W") {
			return pb.WireType_FLOAT64
		}
		return pb.WireType_JSON
	}
	return wireOfType(f.Type())
}

func wireOfType(t reflect.Type) pb.WireType {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool:
		return pb.WireType_BOOL
	case reflect.String:
		return pb.WireType_STRING
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return pb.WireType_FLOAT64
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return pb.WireType_STRING
		}
	case reflect.Struct:
		v := reflect.New(t).Elem()
		_, mult := field(v, "multiplier")
		if _, ok := field(v, "value"); ok && mult {
			return pb.WireType_FLOAT64
		}
		if _, ok := field(v, "displacement"); ok && mult {
			return pb.WireType_FLOAT64
		}
		if val, ok := field(v, "value"); ok {
			return wireOfType(val.Type())
		}
		if h, ok := t.FieldByName("Href"); ok && h.Type.Kind() == reflect.String {
			return pb.WireType_STRING
		}
	}
	return pb.WireType_JSON
}
