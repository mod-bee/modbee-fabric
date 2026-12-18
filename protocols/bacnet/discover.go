// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	gobacnet "github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/client"
	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/internal/bacnetport"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// DiscoverConfig is what discovery starts from (edge-contract FIELD_PROTOCOLS 'bacnet' discovery fields): the BACnet
// port, and — for devices on subnets a broadcast does not reach — the BBMD to register with as a foreign device.
type DiscoverConfig struct {
	Port    int    `json:"port"`
	BBMD    string `json:"bbmd"`
	BBMDTTL int    `json:"bbmdTtl"`
	// HasObject finds the devices that hold an object (Who-Has) instead of every device (Who-Is): an object's name
	// (AHU-1 Supply Temp) or identifier (analog-input,1).
	HasObject string `json:"hasObject"`
	// Datalink "sc" discovers through the site's BACnet/SC hub, the gateway a node of it with the SC settings a
	// connection has (each device found is a connection over the same hub).
	Datalink      string `json:"datalink"`
	SCPrimaryHub  string `json:"scPrimaryHub"`
	SCFailoverHub string `json:"scFailoverHub"`
	SCCertPem     string `json:"scCertPem"`
	SCKeyPem      string `json:"scKeyPem"`
	SCCaPem       string `json:"scCaPem"`
	SCLegacyHello bool   `json:"scLegacyHello"`
}

// discoverOverSC is Discover through a BACnet/SC hub: a Who-Is (or Who-Has) as a broadcast the hub passes to every
// node, each device that answers a connection over the same hub.
func (p Protocol) discoverOverSC(ctx context.Context, c DiscoverConfig, send func(*pb.DiscoveredDevice) error) error {
	conn := Config{Datalink: "sc", SCPrimaryHub: c.SCPrimaryHub, SCFailoverHub: c.SCFailoverHub, SCCertPem: c.SCCertPem, SCKeyPem: c.SCKeyPem,
		SCCaPem: c.SCCaPem, SCLegacyHello: c.SCLegacyHello}
	node, err := conn.scNode()
	if err != nil {
		return err
	}
	cl, err := client.New(client.WithTransport(node))
	if err != nil {
		_ = node.Close()
		return err
	}
	defer func() { _ = cl.Close() }()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = node.WaitConnected(wait)
	cancel()
	if err != nil {
		return fmt.Errorf("no BACnet/SC hub connection: %w", err)
	}
	found, err := p.find(ctx, cl, c.HasObject)
	if err != nil {
		return err
	}
	sort.Slice(found, func(i, j int) bool { return found[i].instance < found[j].instance })
	via := drv.Say("BACnet/SC hub {hub}", "hub", strings.TrimSpace(c.SCPrimaryHub))
	for _, d := range found {
		cfg := map[string]any{"datalink": "sc", "scPrimaryHub": conn.SCPrimaryHub, "scFailoverHub": conn.SCFailoverHub, "scCaPem": conn.SCCaPem,
			"scCertPem": conn.SCCertPem, "scKeyPem": conn.SCKeyPem, "scLegacyHello": conn.SCLegacyHello, "deviceInstance": d.instance}
		vals := []any{"instance", d.instance, "holds", d.has}
		v, vmac := sc.VMACOf(d.peer)
		if vmac {
			vals = append(vals, "vmac", v.String())
		}
		var desc drv.Words
		switch {
		case vmac && d.has != "":
			desc = drv.Say("BACnet device {instance} through the BACnet/SC hub (VMAC {vmac}), holding {holds}", vals...)
		case vmac:
			desc = drv.Say("BACnet device {instance} through the BACnet/SC hub (VMAC {vmac})", vals...)
		case d.has != "":
			desc = drv.Say("BACnet device {instance} through the BACnet/SC hub, holding {holds}", vals...)
		default:
			desc = drv.Say("BACnet device {instance} through the BACnet/SC hub", vals...)
		}
		js, _ := json.Marshal(cfg)
		if err := send(drv.Found(p.foundDevice(ctx, string(js), int(d.instance)), desc, via)); err != nil {
			return err
		}
	}
	return nil
}

// window is how long a discovery collects I-Am answers: a few seconds, less when the request ends sooner (the devices
// found are named after it).
func window(ctx context.Context) time.Duration {
	w := 4 * time.Second
	if d, ok := ctx.Deadline(); ok {
		w = min(w, time.Until(d)/2)
	}
	return max(w, 500*time.Millisecond)
}

// bbmdEndpoint is a BBMD's address: ip, or ip:port (the BACnet port when left out).
func bbmdEndpoint(s string, port int) (bip.Endpoint, error) {
	host, p := s, strconv.Itoa(port)
	if h, pp, err := net.SplitHostPort(s); err == nil {
		host, p = h, pp
	}
	ap, err := netip.ParseAddrPort(net.JoinHostPort(host, p))
	if err != nil || !ap.Addr().Is4() {
		return bip.Endpoint{}, fmt.Errorf("%q is not a BBMD address (an IP address, or ip:port)", s)
	}
	return bip.NewEndpoint(ap), nil
}

// Discover sends a Who-Is — or a Who-Has, for the devices holding an object — broadcast, or distributed by a BBMD the
// gateway registers with as a foreign device, and streams each device that answers as the connection settings that
// reach it (its address, its instance, the route behind a router), named by its device object's name when it says.
func (p Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var c DiscoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	if c.Datalink == "sc" {
		return p.discoverOverSC(ctx, c, send)
	}
	if c.Port == 0 {
		c.Port = 47808
	}
	opts := []client.Option{client.WithPort(c.Port)}
	via := drv.Say("broadcast")
	var bbmd *bip.Endpoint // the BBMD discovery goes through, when set
	if b := strings.TrimSpace(c.BBMD); b != "" {
		ep, err := bbmdEndpoint(b, c.Port)
		if err != nil {
			return err
		}
		ttl := 60 * time.Second
		if c.BBMDTTL > 0 {
			ttl = time.Duration(c.BBMDTTL) * time.Second
		}
		opts = append(opts, client.WithForeignDevice(client.ForeignDeviceConfig{BBMD: ep, TTL: ttl}))
		via, bbmd = drv.Say("BBMD {address}", "address", ep.String()), &ep
	}
	// The BACnet port when it is free (a device that answers Who-Is by broadcast reaches only that), else any port. The
	// program's sockets on the port bind with SO_REUSEADDR (internal/bacnetport): one of them on every address.
	var cl *client.Client
	release, err := bacnetport.Hold(c.Port, "another BACnet connection or the BACnet server")
	if err == nil {
		if cl, err = client.New(append([]client.Option{client.WithLocalAddr(fmt.Sprintf("0.0.0.0:%d", c.Port)), client.WithReuseAddr()}, opts...)...); err != nil {
			release()
		} else {
			defer release()
		}
	}
	if err != nil {
		if cl, err = client.New(append([]client.Option{client.WithLocalAddr("0.0.0.0:0")}, opts...)...); err != nil {
			return err
		}
	}
	defer func() { _ = cl.Close() }()
	// A Who-Is sent before the BBMD accepts the registration would not go out: wait for it, a few seconds at most.
	if bbmd != nil {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := cl.WaitForeignDeviceRegistered(rctx)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = errors.New("no answer to its Register-Foreign-Device within 5 s")
		}
		if err != nil {
			return fmt.Errorf("the BBMD at %s did not accept the gateway as a foreign device: %w", bbmd, err)
		}
	}
	found, err := p.find(ctx, cl, c.HasObject)
	if err != nil {
		return err
	}
	// The routers, and the networks each serves: a routed device's description names its router.
	_ = cl.WhoIsRouterToNetwork(ctx, nil)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(min(routersWait, window(ctx))):
	}
	serves := map[string][]uint16{}
	for _, r := range cl.AllRoutes() {
		serves[r.NextHop.String()] = append(serves[r.NextHop.String()], r.Network)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].instance < found[j].instance })
	for _, d := range found {
		// The device's own address: where a BBMD forwarded its answer from, else who sent it.
		at := d.origin
		if !at.IsValid() {
			at = d.peer
		}
		if !at.IsValid() {
			continue
		}
		n := d.address.Network()
		routed := n != 0 && !d.address.IsBroadcast()
		if routed && !d.peer.IsValid() {
			if rs := cl.Routes(n); len(rs) > 0 {
				at = rs[0].NextHop // the router to its network, from Who-Is-Router-To-Network
			}
		}
		host, port := at.Addr.Addr().String(), int(at.Addr.Port())
		cfg := map[string]any{"host": host, "port": port, "deviceInstance": d.instance}
		vals := []any{"instance", d.instance, "address", net.JoinHostPort(host, strconv.Itoa(port)), "network", int(n), "holds", d.has}
		var nets []int
		if routed {
			cfg["reach"], cfg["network"], cfg["deviceAddress"] = "router", int(n), routedAddress(d.address.MAC())
			for _, x := range serves[at.String()] {
				nets = append(nets, int(x))
			}
			sort.Ints(nets)
			vals = append(vals, "networks", strings.Trim(fmt.Sprint(nets), "[]"))
		}
		desc := bacnetFound(routed, len(nets) > 0, d.has != "", vals)
		js, _ := json.Marshal(cfg)
		if err := send(drv.Found(p.foundDevice(ctx, string(js), int(d.instance)), desc, via)); err != nil {
			return err
		}
	}
	return nil
}

// found is a device that answered a discovery, and the object it holds when it answered a Who-Has.
type found struct {
	instance     uint32
	address      gobacnet.Address
	origin, peer bip.Endpoint
	has          string
}

// find runs the discovery: Who-Is for every device, or Who-Has for those holding an object (by name or identifier).
func (Protocol) find(ctx context.Context, cl *client.Client, hasObject string) ([]found, error) {
	var out []found
	if h := strings.TrimSpace(hasObject); h != "" {
		opts := client.WhoHasOptions{Window: window(ctx)}
		if id, err := parseObject(h); err == nil {
			opts.Object = &id
		} else {
			opts.Name = &gobacnet.CharacterString{Encoding: gobacnet.CharacterEncodingUTF8, Value: h}
		}
		seen, err := cl.DiscoverObjects(ctx, opts)
		if err != nil {
			return nil, err
		}
		dup := map[uint32]bool{}
		for _, o := range seen {
			if dup[o.DeviceInstance] {
				continue
			}
			dup[o.DeviceInstance] = true
			name, _ := text(gobacnet.ApplicationValue{Kind: gobacnet.ValueCharacterString, Character: o.Name})
			out = append(out, found{instance: o.DeviceInstance, address: o.Address, origin: o.Origin, peer: o.ImmediatePeer,
				has: fmt.Sprintf("%s (%s)", name, objectText(o.Object))})
		}
		return out, nil
	}
	seen, err := cl.Discover(ctx, client.DiscoveryOptions{Window: window(ctx)})
	if err != nil {
		return nil, err
	}
	for _, d := range seen {
		out = append(out, found{instance: d.Instance, address: d.Address, origin: d.Origin, peer: d.ImmediatePeer})
	}
	return out, nil
}

// routedAddress is a routed device's address as the connection takes it: an MS/TP station as its number, a BACnet/IP
// device as ip:port.
func routedAddress(m gobacnet.MAC) string {
	b := m.Bytes()
	switch len(b) {
	case 1:
		return strconv.Itoa(int(b[0]))
	case 6:
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[:4])), uint16(b[4])<<8|uint16(b[5])).String()
	}
	return m.String()
}

// foundDevice is a found device named by its object name ("AHU-1 (1001)"), or "Device 1001" when it does not answer
// in time.
func (p Protocol) foundDevice(ctx context.Context, configJSON string, instance int) *pb.DiscoveredDevice {
	fallback := drv.Named(&pb.DiscoveredDevice{ConfigJson: configJSON}, drv.Say("Device {instance}", "instance", instance))
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := p.Dial(cctx, strings.Replace(configJSON, "}", `,"timeoutMs":2000}`, 1))
	if err != nil {
		return fallback
	}
	defer func() { _ = c.Close() }()
	if name, err := c.(*conn).deviceName(cctx); err == nil && name != "" {
		return &pb.DiscoveredDevice{Name: fmt.Sprintf("%s (%d)", name, instance), ConfigJson: configJSON}
	}
	return fallback
}

// pointTypes: the object types a tag reads (their present value), as the wire type a browse offers.
var pointTypes = map[gobacnet.ObjectType]pb.WireType{
	gobacnet.ObjectTypeAnalogInput: pb.WireType_FLOAT32, gobacnet.ObjectTypeAnalogOutput: pb.WireType_FLOAT32, gobacnet.ObjectTypeAnalogValue: pb.WireType_FLOAT32,
	objectTypeLargeAnalogValue:     pb.WireType_FLOAT64,
	gobacnet.ObjectTypeBinaryInput: pb.WireType_BOOL, gobacnet.ObjectTypeBinaryOutput: pb.WireType_BOOL, gobacnet.ObjectTypeBinaryValue: pb.WireType_BOOL,
	gobacnet.ObjectTypeMultiStateInput: pb.WireType_UINT32, gobacnet.ObjectTypeMultiStateOutput: pb.WireType_UINT32, gobacnet.ObjectTypeMultiStateValue: pb.WireType_UINT32,
	gobacnet.ObjectTypeIntegerValue: pb.WireType_INT32, gobacnet.ObjectTypePositiveIntegerValue: pb.WireType_UINT32, gobacnet.ObjectTypeAccumulator: pb.WireType_UINT32,
	gobacnet.ObjectTypePulseConverter: pb.WireType_FLOAT32, gobacnet.ObjectTypeCharacterStringValue: pb.WireType_STRING,
}

// Browse walks the device: its objects (a point's node is its present value), then under an object its properties
// (and the service points it has), and under a structured view its members.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if c.cfg.DeviceInstance == nil {
		return fmt.Errorf("set the connection's device instance to browse its objects (Find devices fills it in)")
	}
	limit := int(req.GetLimit())
	sent := 0
	emit := func(n *pb.BrowseNode) error {
		if limit > 0 && sent >= limit {
			return nil
		}
		sent++
		n.Parent = req.GetFrom()
		return send(n)
	}
	from := strings.TrimSpace(req.GetFrom())
	if from == "" {
		list, err := c.cl.ReadObjectList(ctx, c.target, c.device(), 0)
		if err != nil {
			return fmt.Errorf("reading device %d's object list: %w", *c.cfg.DeviceInstance, err)
		}
		if limit > 0 && len(list) > limit {
			list = list[:limit]
		}
		return c.objectNodes(ctx, list, emit)
	}
	head, _, _ := strings.Cut(from, "/")
	obj, err := parseObject(head)
	if err != nil {
		return err
	}
	if obj.Type == gobacnet.ObjectTypeStructuredView {
		if err := c.viewMembers(ctx, obj, emit); err != nil {
			return err
		}
	}
	return c.propertyNodes(ctx, obj, emit)
}

// objectNodes sends one node per object, named by its object name: a point as its present value.
func (c *conn) objectNodes(ctx context.Context, ids []gobacnet.ObjectIdentifier, emit func(*pb.BrowseNode) error) error {
	for start := 0; start < len(ids); start += perRequest {
		batch := ids[start:min(start+perRequest, len(ids))]
		names := make([]point, len(batch))
		for i, id := range batch {
			names[i] = point{object: id, prop: gobacnet.PropertyReference{Identifier: gobacnet.PropertyObjectName}}
		}
		res, err := c.batch(ctx, names)
		if err != nil {
			return err
		}
		texts := c.stateTexts(ctx, batch)
		for i, id := range batch {
			obj := objectText(id)
			name := strings.ReplaceAll(obj, ",", " ")
			if s, ok := text(res[i].v); res[i].err == nil && ok && s != "" {
				name = s
			}
			n := &pb.BrowseNode{Address: obj, Name: name, HasChildren: true, Description: strings.ReplaceAll(obj, ",", " ")}
			if w, ok := pointTypes[id.Type]; ok {
				n.Address, n.Readable, n.Writable, n.WireType, n.Count = obj+"/present-value", true, commandable(id.Type), w, 1
				n.ValueTexts = texts[i]
			}
			if err := emit(n); err != nil {
				return err
			}
		}
	}
	return nil
}

// viewMembers sends a structured view's members on this device.
func (c *conn) viewMembers(ctx context.Context, view gobacnet.ObjectIdentifier, emit func(*pb.BrowseNode) error) error {
	v, err := c.cl.ReadProperty(ctx, c.target, view, gobacnet.PropertyReference{Identifier: gobacnet.PropertySubordinateList})
	if err != nil {
		if refused(err) {
			return nil
		}
		return err
	}
	var ids []gobacnet.ObjectIdentifier
	dev := c.device()
	var device *gobacnet.ObjectIdentifier
	for _, el := range constructed(v).Elements {
		// BACnetDeviceObjectReference: device [0] (optional, another device's object), then object [1].
		switch {
		case el.Context && el.TagNumber == 0:
			id, err := contextObject(el)
			if err == nil {
				device = &id
			}
		case el.Context && el.TagNumber == 1:
			id, err := contextObject(el)
			if err == nil && (device == nil || *device == dev) {
				ids = append(ids, id)
			}
			device = nil
		}
	}
	return c.objectNodes(ctx, ids, emit)
}

func contextObject(el gobacnet.Element) (gobacnet.ObjectIdentifier, error) {
	if el.Value.Kind == gobacnet.ValueObjectID {
		return el.Value.ObjectID, nil
	}
	return gobacnet.ContextObjectID(el)
}

// browseServices: the service points a browse offers under an object, by what it is.
func browseServices(obj gobacnet.ObjectIdentifier, eventing bool) []*pb.BrowseNode {
	node := func(s string, w pb.WireType, writable bool, desc string) *pb.BrowseNode {
		return &pb.BrowseNode{Address: objectText(obj) + "/@" + s, Name: "@" + s, Readable: true, Writable: writable, WireType: w, Count: 1, Description: desc}
	}
	var out []*pb.BrowseNode
	switch obj.Type {
	case gobacnet.ObjectTypeDevice:
		out = append(out,
			node("time-sync", pb.WireType_DATETIME, true, "The device's clock; a write sets it (TimeSynchronization)"),
			node("alarm-summary", pb.WireType_JSON, false, "The device's active alarms (GetAlarmSummary)"),
			node("event-information", pb.WireType_JSON, false, "Objects with an active event or an unacknowledged transition (GetEventInformation)"),
			node("enrollment-summary", pb.WireType_JSON, false, "The device's event enrollments (GetEnrollmentSummary)"),
			node("events", pb.WireType_JSON, false, "The newest event notification the device sent the gateway"),
			node("routers", pb.WireType_JSON, false, "The BACnet routers and the networks each serves (Who-Is-Router-To-Network)"),
			node("who-am-i", pb.WireType_JSON, false, "Devices without an identity that asked for one (Who-Am-I)"),
			node("you-are", pb.WireType_JSON, true, "Gives an asking device its instance and address (You-Are)"))
	case gobacnet.ObjectTypeFile:
		out = append(out, node("contents", pb.WireType_BYTES, true, "The file's contents (AtomicReadFile, AtomicWriteFile)"))
	}
	if eventing && obj.Type != gobacnet.ObjectTypeDevice {
		out = append(out, node("events", pb.WireType_JSON, false, "The newest event notification of this object"),
			node("acknowledge", pb.WireType_JSON, true, "Acknowledged transitions; a write of an event state acknowledges it (AcknowledgeAlarm)"))
	}
	return out
}

// propertyNodes sends an object's properties (its property list, or every property it gives for ALL), each as the
// wire type its value reads as, then its service points.
func (c *conn) propertyNodes(ctx context.Context, obj gobacnet.ObjectIdentifier, emit func(*pb.BrowseNode) error) error {
	props, err := c.cl.ReadPropertyList(ctx, c.target, obj, 0)
	// property-list leaves out the properties every object has.
	props = append([]gobacnet.PropertyIdentifier{gobacnet.PropertyObjectName, gobacnet.PropertyObjectType, gobacnet.PropertyObjectIdentifier}, props...)
	var values []result
	if err != nil {
		if !refused(err) {
			return err
		}
		// A device older than property-list: every property, by ReadPropertyMultiple of ALL.
		got, err := c.cl.ReadPropertyMultiple(ctx, c.target, []service.ReadAccessSpecification{{Object: obj, Properties: []gobacnet.PropertyReference{{Identifier: gobacnet.PropertyAll}}}})
		if err != nil {
			if refused(err) {
				return nil
			}
			return err
		}
		props = nil
		for _, r := range got {
			for _, pr := range r.Properties {
				props = append(props, pr.Property.Identifier)
				values = append(values, result{pr.Value, pr.Err})
			}
		}
	} else {
		pts := make([]point, len(props))
		for i, id := range props {
			pts[i] = point{object: obj, prop: gobacnet.PropertyReference{Identifier: id}}
		}
		for start := 0; start < len(pts); start += perRequest {
			res, err := c.batch(ctx, pts[start:min(start+perRequest, len(pts))])
			if err != nil {
				return err
			}
			values = append(values, res...)
		}
	}
	eventing := false
	for i, id := range props {
		eventing = eventing || id == gobacnet.PropertyEventState
		p := point{object: obj, prop: gobacnet.PropertyReference{Identifier: id}}
		w := wireOf(p, values[i])
		n := &pb.BrowseNode{Address: objectText(obj) + "/" + propName(id), Name: propName(id), Readable: true, WireType: w, Count: 1,
			Writable: p.isPresentValue() && commandable(obj.Type)}
		if err := emit(n); err != nil {
			return err
		}
	}
	for _, n := range browseServices(obj, eventing) {
		if err := emit(n); err != nil {
			return err
		}
	}
	return nil
}

// wireOf is the wire type a property's value reads as.
func wireOf(p point, r result) pb.WireType {
	if p.isLog() || r.err != nil {
		return pb.WireType_JSON
	}
	if p.isPresentValue() {
		if w, ok := pointTypes[p.object.Type]; ok {
			return w
		}
	}
	switch r.v.Kind {
	case gobacnet.ValueBoolean:
		return pb.WireType_BOOL
	case gobacnet.ValueUnsigned, gobacnet.ValueEnumerated:
		return pb.WireType_UINT32
	case gobacnet.ValueSigned:
		return pb.WireType_INT32
	case gobacnet.ValueReal:
		return pb.WireType_FLOAT32
	case gobacnet.ValueDouble:
		return pb.WireType_FLOAT64
	case gobacnet.ValueCharacterString, gobacnet.ValueDate, gobacnet.ValueTime, gobacnet.ValueObjectID:
		return pb.WireType_STRING
	case gobacnet.ValueOctetString:
		return pb.WireType_BYTES
	}
	return pb.WireType_JSON
}

// stateTexts reads what each object of a batch names its values (a multi-state object's state-text, a binary one's
// inactive-text and active-text), as its tag's value texts — nil for an object that names none or does not answer.
func (c *conn) stateTexts(ctx context.Context, batch []gobacnet.ObjectIdentifier) []*pb.ValueTexts {
	out := make([]*pb.ValueTexts, len(batch))
	prop := func(id gobacnet.ObjectIdentifier, p gobacnet.PropertyIdentifier) point {
		return point{object: id, prop: gobacnet.PropertyReference{Identifier: p}}
	}
	var pts []point
	var owner []int
	for i, id := range batch {
		switch id.Type {
		case gobacnet.ObjectTypeMultiStateInput, gobacnet.ObjectTypeMultiStateOutput, gobacnet.ObjectTypeMultiStateValue:
			pts, owner = append(pts, prop(id, gobacnet.PropertyStateText)), append(owner, i)
		case gobacnet.ObjectTypeBinaryInput, gobacnet.ObjectTypeBinaryOutput, gobacnet.ObjectTypeBinaryValue:
			pts = append(pts, prop(id, gobacnet.PropertyInactiveText), prop(id, gobacnet.PropertyActiveText))
			owner = append(owner, i, i)
		}
	}
	if len(pts) == 0 {
		return out
	}
	res, err := c.batch(ctx, pts)
	if err != nil {
		return out
	}
	textOf := func(k int) string {
		if res[k].err != nil {
			return ""
		}
		s, _ := text(res[k].v)
		return s
	}
	for k := 0; k < len(pts); k++ {
		i := owner[k]
		if pts[k].prop.Identifier == gobacnet.PropertyStateText {
			if res[k].err != nil {
				continue
			}
			var list []string
			for _, el := range constructed(res[k].v).Elements {
				s, _ := text(el.Value)
				list = append(list, s)
			}
			out[i] = multiStateTexts(list)
			continue
		}
		inactive, active := textOf(k), ""
		if k+1 < len(pts) && owner[k+1] == i {
			active = textOf(k + 1)
			k++
		}
		out[i] = binaryTexts(inactive, active)
	}
	return out
}

// multiStateTexts: a multi-state object's present value runs from 1, and STATE_TEXT names each in order.
func multiStateTexts(list []string) *pb.ValueTexts {
	var entries []*pb.ValueText
	for i, t := range list {
		if t != "" {
			entries = append(entries, &pb.ValueText{Value: fmt.Sprint(i + 1), Text: t})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return &pb.ValueTexts{Mode: "value", Entries: entries}
}

// binaryTexts: a binary object's inactive state is 0, its active state 1.
func binaryTexts(inactive, active string) *pb.ValueTexts {
	var entries []*pb.ValueText
	if inactive != "" {
		entries = append(entries, &pb.ValueText{Value: "0", Text: inactive})
	}
	if active != "" {
		entries = append(entries, &pb.ValueText{Value: "1", Text: active})
	}
	if len(entries) == 0 {
		return nil
	}
	return &pb.ValueTexts{Mode: "value", Entries: entries}
}

// bacnetFound is a device found over BACnet/IP in words: its address, the network behind its router (and the networks
// that router serves), and what it holds.
func bacnetFound(routed, router, holds bool, vals []any) drv.Words {
	switch {
	case routed && router && holds:
		return drv.Say("BACnet device {instance} at {address}, network {network} behind it (a router to networks {networks}), holding {holds}", vals...)
	case routed && router:
		return drv.Say("BACnet device {instance} at {address}, network {network} behind it (a router to networks {networks})", vals...)
	case routed && holds:
		return drv.Say("BACnet device {instance} at {address}, network {network} behind it, holding {holds}", vals...)
	case routed:
		return drv.Say("BACnet device {instance} at {address}, network {network} behind it", vals...)
	case holds:
		return drv.Say("BACnet device {instance} at {address}, holding {holds}", vals...)
	}
	return drv.Say("BACnet device {instance} at {address}", vals...)
}
