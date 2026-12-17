// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package profinet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-profinet/dcp"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	return browse(c.layout, req, send)
}

// BrowseModel walks the device as the connection's GSDML file and chosen modules lay it out, with no connection to
// it (drv.ModelBrowser): a person picks points before the device is on the network.
func (Protocol) BrowseModel(ctx context.Context, configJSON string, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) (bool, error) {
	c, err := configOf(configJSON)
	if err != nil {
		return false, nil
	}
	l, err := load(c)
	if err != nil {
		return true, err
	}
	return true, browse(l, req, send)
}

type browser struct {
	send  func(*pb.BrowseNode) error
	limit int
	sent  int
}

var errLimit = errors.New("the browse limit is reached")

func (b *browser) node(n *pb.BrowseNode) error {
	if b.limit > 0 && b.sent >= b.limit {
		return errLimit
	}
	b.sent++
	return b.send(n)
}

func (b *browser) point(parent, address, name, desc string, w pb.WireType, writable bool) error {
	return b.node(&pb.BrowseNode{Address: address, Name: name, Parent: parent, Readable: true, Writable: writable, WireType: w, Description: desc})
}

// The tree: the device's own points, a folder per slot, in it a folder per submodule with its data items, statuses,
// records, diagnosis and alarms; I&M and the station (DCP) as folders of their own.
func browse(l *layout, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	b := &browser{send: send, limit: int(req.GetLimit())}
	from := req.GetFrom()
	var err error
	switch {
	case from == "":
		err = b.root(l)
	case from == "im" || strings.HasSuffix(from, "/im"):
		err = b.im(l, strings.TrimSuffix(strings.TrimSuffix(from, "im"), "/"))
	case from == "station":
		err = b.station()
	case strings.HasPrefix(from, "slot:"):
		n, perr := strconv.Atoi(strings.TrimPrefix(from, "slot:"))
		if perr != nil {
			return fmt.Errorf("%q is not a slot to browse", from)
		}
		err = b.slot(l, uint16(n))
	default:
		at, perr := parseFolder(from)
		if perr != nil {
			return fmt.Errorf("%q is not a slot, submodule, im or station to browse", from)
		}
		err = b.submodule(l, at)
	}
	if errors.Is(err, errLimit) {
		return nil
	}
	return err
}

func parseFolder(s string) (slotSub, error) {
	slot, sub, ok := strings.Cut(s, ".")
	if !ok {
		return slotSub{}, errors.New("not a submodule")
	}
	return parseAt(slot, sub)
}

func (b *browser) root(l *layout) error {
	id := l.model.Identity
	if err := b.node(&pb.BrowseNode{Address: "station", Name: "Station (DCP)", HasChildren: true,
		Description: "The device's name, address and signal, as DCP reads and sets them"}); err != nil {
		return err
	}
	if err := b.node(drv.Described(&pb.BrowseNode{Address: "im", Name: "Identification (I&M)", HasChildren: true}, drv.Say("{vendor} {station}: order, serial, revisions, plant designation", "vendor", id.VendorName, "station", id.TypeOfStation))); err != nil {
		return err
	}
	for _, p := range []struct{ a, n, d string }{
		{"state", "State", "The connection's state: offline, resolving, connecting, parameterizing, running"},
		{"diagnosis", "Diagnosis", "Every diagnosis entry the device holds, as JSON"},
		{"alarms", "Alarms", "Each alarm the device sends (process, diagnosis, pull, plug…), as JSON"},
		{"module-diff", "Module differences", "The submodules the device reports as different from the GSDML configuration"},
		{"statistics", "Statistics", "The connection's counters: connects, aborts, alarms, frames, cycle jitter"},
	} {
		w := pb.WireType_JSON
		if p.a == "state" {
			w = pb.WireType_STRING
		}
		if err := b.point("", p.a, p.n, p.d, w, false); err != nil {
			return err
		}
	}
	seen := map[uint16]bool{}
	for _, at := range l.order {
		if seen[at.slot] {
			continue
		}
		seen[at.slot] = true
		s := l.subs[at]
		name := fmt.Sprintf("Slot %d: %s", at.slot, s.module)
		if err := b.node(&pb.BrowseNode{Address: "slot:" + strconv.Itoa(int(at.slot)), Name: name, HasChildren: true}); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) slot(l *layout, slot uint16) error {
	for _, at := range l.order {
		if at.slot != slot {
			continue
		}
		s := l.subs[at]
		ident := fmt.Sprintf("0x%X", s.ident)
		desc := drv.Say("Submodule {ident}", "ident", ident)
		if s.inLen > 0 || s.outLen > 0 {
			desc = drv.Say("Submodule {ident}, {in} bytes in, {out} bytes out", "ident", ident, "in", s.inLen, "out", s.outLen)
		}
		if err := b.node(drv.Described(&pb.BrowseNode{Address: at.String(), Name: fmt.Sprintf("%s %s", at, s.name), Parent: "slot:" + strconv.Itoa(int(slot)),
			HasChildren: true}, desc)); err != nil {
			return err
		}
	}
	return nil
}

func (b *browser) submodule(l *layout, at slotSub) error {
	s, err := l.sub(at)
	if err != nil {
		return err
	}
	parent := at.String()
	dir := func(items []dataItem, word string, length int, writable bool) error {
		if length == 0 {
			return nil
		}
		for i, d := range items {
			n := drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("%s/%s/%d", at, word, i), Name: d.name, Parent: parent, Readable: true, Writable: writable,
				WireType: d.wire}, drv.Say("{type}, byte {offset}", "type", d.dataType, "offset", d.offset))
			if len(d.bits) > 0 {
				vt := &pb.ValueTexts{Mode: "bits"}
				for _, bt := range d.bits {
					vt.Entries = append(vt.Entries, &pb.ValueText{Value: strconv.Itoa(bt.bit), Text: bt.text})
				}
				n.ValueTexts = vt
			}
			if err := b.node(n); err != nil {
				return err
			}
		}
		label := "All input data"
		xs, xsName, xsDesc := "iops", "Input status (IOPS)", "The device's provider status of these inputs: 128 good, 0 bad"
		if word == "out" {
			label, xs, xsName, xsDesc = "All output data", "iocs", "Output status (IOCS)", "The device's consumer status of these outputs: 128 good, 0 bad"
		}
		if err := b.point(parent, fmt.Sprintf("%s/%s", at, word), label, fmt.Sprintf("%d bytes", length), pb.WireType_BYTES, writable); err != nil {
			return err
		}
		return b.point(parent, fmt.Sprintf("%s/%s", at, xs), xsName, xsDesc, pb.WireType_UINT8, false)
	}
	if err := dir(s.in, "in", s.inLen, false); err != nil {
		return err
	}
	if err := dir(s.out, "out", s.outLen, true); err != nil {
		return err
	}
	for _, r := range s.records {
		name := r.Name
		if name == "" {
			name = fmt.Sprintf("Record %#x", uint16(r.Index))
		}
		if err := b.point(parent, fmt.Sprintf("%s/record/%#x", at, uint16(r.Index)), name, fmt.Sprintf("Parameter record, %d bytes", r.Length),
			pb.WireType_BYTES, !r.ReadOnly); err != nil {
			return err
		}
	}
	if at.slot == 0 || s.writableIM != "" {
		if err := b.node(&pb.BrowseNode{Address: parent + "/im", Name: "Identification (I&M)", Parent: parent, HasChildren: true}); err != nil {
			return err
		}
	}
	if err := b.point(parent, parent+"/diagnosis", "Diagnosis", "This submodule's diagnosis entries, as JSON", pb.WireType_JSON, false); err != nil {
		return err
	}
	return b.point(parent, parent+"/alarms", "Alarms", "Each alarm the device sends for this submodule, as JSON", pb.WireType_JSON, false)
}

func (b *browser) im(l *layout, at string) error {
	pre, parent := "", "im"
	if at != "" {
		pre, parent = at+"/", at+"/im"
	}
	names := map[string]string{"vendorId": "Vendor ID", "orderId": "Order ID", "serialNumber": "Serial number", "hardwareRevision": "Hardware revision",
		"softwareRevision": "Software revision", "revisionCounter": "Revision counter", "profileId": "Profile ID", "profileType": "Profile type",
		"version": "I&M version", "supported": "I&M records supported", "tagFunction": "Function tag", "tagLocation": "Location tag",
		"date": "Installation date", "descriptor": "Descriptor", "signature": "Signature"}
	for n, fields := range imFields {
		for _, f := range fields {
			a := address{kind: kindIM, im: n, field: f}
			w := a.wires()[0]
			if err := b.point(parent, fmt.Sprintf("%sim%d/%s", pre, n, f), names[f], fmt.Sprintf("I&M%d", n), w, a.writable()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *browser) station() error {
	for _, p := range []struct {
		a, n, d string
		w       pb.WireType
		write   bool
	}{
		{"station/name", "Station name", "The device's NameOfStation; written: set by DCP", pb.WireType_STRING, true},
		{"station/ip", "IP address", "As 192.168.0.10/24 and the gateway after a space; written: set by DCP", pb.WireType_STRING, true},
		{"station/mac", "MAC address", "The device's MAC address", pb.WireType_STRING, false},
		{"station/signal", "Signal", "Written true: the device flashes its LED to be found", pb.WireType_BOOL, true},
	} {
		if err := b.point("station", p.a, p.n, p.d, p.w, p.write); err != nil {
			return err
		}
	}
	return nil
}

// discoverConfig is what finding devices asks: the interface to ask on and how long to listen.
type discoverConfig struct {
	Interface string `json:"interface"`
	WaitMs    int    `json:"waitMs"`
}

// Discover asks every PROFINET device on the interface to identify itself (DCP Identify All); each that answers
// comes back as a connection's settings: its interface, station name, MAC address and IP address.
func (p *Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var dc discoverConfig
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &dc); err != nil {
			return fmt.Errorf("the discovery settings: %w", err)
		}
	}
	if strings.TrimSpace(dc.Interface) == "" {
		return errors.New("the network interface to search is required (ip link show lists them)")
	}
	wait := time.Duration(dc.WaitMs) * time.Millisecond
	if wait <= 0 {
		wait = 2 * time.Second
	}
	n, err := p.nodes.acquire(dc.Interface)
	if err != nil {
		return err
	}
	defer p.nodes.release(dc.Interface, n)
	ids, err := n.ctrl.DCP().Identify(ctx, dcp.FilterAll(), dcp.IdentifyOptions{Wait: wait})
	if err != nil && len(ids) == 0 {
		return fmt.Errorf("DCP Identify on %s: %w", dc.Interface, err)
	}
	for _, id := range ids {
		cfg := map[string]any{"interface": dc.Interface, "stationName": id.NameOfStation}
		dev := &pb.DiscoveredDevice{Name: id.NameOfStation}
		if dev.Name == "" {
			cfg["mac"] = id.MAC.String()
			drv.Named(dev, drv.Say("(no name) {mac}", "mac", id.MAC.String()))
		}
		if !id.IP.IsZero() && !id.IP.Addr.IsUnspecified() {
			cfg["ip"] = suiteText(dcp.IPSuite{Addr: id.IP.Addr, Mask: id.IP.Mask})
			if id.IP.Gateway.IsValid() && !id.IP.Gateway.IsUnspecified() {
				cfg["gateway"] = id.IP.Gateway.String()
			}
		}
		raw, _ := json.Marshal(cfg)
		dev.ConfigJson = string(raw)
		station := id.TypeOfStation
		if station == "" {
			station = "PROFINET IO"
		}
		ids := []any{"station", station, "vendor", fmt.Sprintf("0x%04X", id.VendorID), "device", fmt.Sprintf("0x%04X", id.DeviceID), "mac", id.MAC.String()}
		desc := drv.Say("{station}, vendor {vendor}, device {device}, MAC {mac}, no IP address yet", ids...)
		if !id.IP.IsZero() {
			desc = drv.Say("{station}, vendor {vendor}, device {device}, MAC {mac}, IP {ip}", append(ids, "ip", id.IP.Addr.String())...)
		}
		if err := send(drv.Found(dev, desc, drv.Say("DCP on {interface}", "interface", dc.Interface))); err != nil {
			return err
		}
	}
	return nil
}
