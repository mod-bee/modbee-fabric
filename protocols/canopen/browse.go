// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	canbus "github.com/otfabric/go-canbus"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/eds"
	"github.com/otfabric/go-canopen/master"
	"github.com/otfabric/go-canopen/od"
	"github.com/otfabric/go-canopen/pdo"
	"github.com/otfabric/go-canopen/sdo"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// wireOf is the wire type a CANopen data type reads as by default.
var wireOf = map[string]pb.WireType{
	"BOOLEAN": pb.WireType_BOOL, "UNSIGNED8": pb.WireType_UINT8, "UNSIGNED16": pb.WireType_UINT16, "UNSIGNED24": pb.WireType_UINT32,
	"UNSIGNED32": pb.WireType_UINT32, "INTEGER8": pb.WireType_INT8, "INTEGER16": pb.WireType_INT16, "INTEGER24": pb.WireType_INT32,
	"INTEGER32": pb.WireType_INT32, "REAL32": pb.WireType_FLOAT32, "REAL64": pb.WireType_FLOAT64, "VISIBLE_STRING": pb.WireType_STRING,
	"UNICODE_STRING": pb.WireType_STRING, "OCTET_STRING": pb.WireType_BYTES, "RECORD": pb.WireType_BYTES,
	"TIME_OF_DAY": pb.WireType_DATETIME, "TIME_DIFFERENCE": pb.WireType_INT64,
	"UNSIGNED40": pb.WireType_UINT64, "UNSIGNED48": pb.WireType_UINT64, "UNSIGNED56": pb.WireType_UINT64, "UNSIGNED64": pb.WireType_UINT64,
	"INTEGER40": pb.WireType_INT64, "INTEGER48": pb.WireType_INT64, "INTEGER56": pb.WireType_INT64, "INTEGER64": pb.WireType_INT64,
}

// typeName is a dictionary data type's name in an address (a DOMAIN is a RECORD), or "" for one a point does not read.
func typeName(t canopen.DataType) string {
	name := t.String()
	if name == "DOMAIN" {
		name = "RECORD"
	}
	if _, ok := typeBytes[name]; !ok {
		return ""
	}
	return name
}

// standardObjects are what a browse asks a node for when no EDS describes it (CiA 301's communication objects).
var standardObjects = []struct {
	index, sub int
	dataType   string
	name       string
	writable   bool
}{
	{0x1000, 0, "UNSIGNED32", "Device type", false}, {0x1001, 0, "UNSIGNED8", "Error register", false},
	{0x1008, 0, "VISIBLE_STRING", "Manufacturer device name", false}, {0x1009, 0, "VISIBLE_STRING", "Manufacturer hardware version", false},
	{0x100A, 0, "VISIBLE_STRING", "Manufacturer software version", false}, {0x1017, 0, "UNSIGNED16", "Producer heartbeat time", true},
	{0x1018, 1, "UNSIGNED32", "Vendor-ID", false}, {0x1018, 2, "UNSIGNED32", "Product code", false},
	{0x1018, 3, "UNSIGNED32", "Revision number", false}, {0x1018, 4, "UNSIGNED32", "Serial number", false},
}

// Browse lists the network: each node that answers a scan (and each the EDS describes), with its objects (the
// EDS's, else CiA 301's communication objects it answers), PDOs (and the objects they map), heartbeat, NMT,
// emergencies, guarding, and a drive's values; the bus-wide SYNC, TIME, NMT and LSS.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.gone(); err != nil {
		return err
	}
	b := &browser{c: c, ctx: ctx, send: send, limit: int(req.GetLimit())}
	err := b.children(strings.TrimSpace(req.GetFrom()), max(int(req.GetDepth()), 1))
	if errors.Is(err, errFull) {
		return nil
	}
	return err
}

var errFull = errors.New("the browse's limit is reached")

type browser struct {
	c     *conn
	ctx   context.Context
	send  func(*pb.BrowseNode) error
	limit int
	sent  int
}

func (b *browser) node(n *pb.BrowseNode, depth int) error {
	if b.limit > 0 && b.sent >= b.limit {
		return errFull
	}
	b.sent++
	if err := b.send(n); err != nil {
		return err
	}
	if n.HasChildren && depth > 1 {
		return b.children(n.Address, depth-1)
	}
	return nil
}

// point sends one point (its parent, name, wire type, whether it reads and writes).
func (b *browser) point(parent, address, name, desc string, w pb.WireType, read, write bool, depth int) error {
	return b.node(&pb.BrowseNode{Address: address, Name: name, Parent: parent, Readable: read, Writable: write, WireType: w, Description: desc}, depth)
}

// children sends the nodes under from ("" for the top), and theirs to depth.
func (b *browser) children(from string, depth int) error {
	switch {
	case from == "":
		return b.top(depth)
	case from == "LSS":
		for _, l := range []struct{ what, desc string }{
			{"UNCONFIGURED", "The devices without a node-ID (a Fastscan): json, or how many"},
			{"ASSIGN", "Written a node-ID: every unconfigured device gets one from it up, stored; read, those given"},
			{"BIT_TIMING", "Written kbit/s: every device's bit timing, stored and activated"},
		} {
			w := pb.WireType_JSON
			if l.what == "BIT_TIMING" {
				w = pb.WireType_UINT16
			}
			if err := b.point("LSS", "LSS:"+l.what, l.what, l.desc, w, l.what != "BIT_TIMING", l.what != "UNCONFIGURED", depth); err != nil {
				return err
			}
		}
		return nil
	case strings.HasPrefix(from, "NODE:"):
		return b.nodeChildren(from, number(strings.TrimPrefix(from, "NODE:"), 8), depth)
	case strings.HasSuffix(from, ":CONFIG"):
		it := &pb.Item{Address: from, WireType: pb.WireType_JSON, BitIndex: -1}
		p, err := tagOf(it)
		if err != nil {
			return err
		}
		return b.mapped(from, p, depth)
	}
	return fmt.Errorf("%q has nothing under it to browse", from)
}

// top sends the nodes on the bus and the bus-wide points.
func (b *browser) top(depth int) error {
	c := b.c
	found, _ := c.m.Scan(b.ctx, nil)
	byNode := map[int]master.NodeInfo{}
	for _, f := range found {
		byNode[int(f.Node)] = f
	}
	for n := range c.edsNodes {
		if _, ok := byNode[n]; !ok {
			byNode[n] = master.NodeInfo{Node: canopen.NodeID(n)}
		}
	}
	nodes := make([]int, 0, len(byNode))
	for n := range byNode {
		nodes = append(nodes, n)
	}
	slices.Sort(nodes)
	for _, n := range nodes {
		f := byNode[n]
		name := fmt.Sprintf("Node %d", n)
		if c.described(n) && c.eds.DeviceInfo.ProductName != "" {
			name += " " + c.eds.DeviceInfo.ProductName
		}
		desc := drv.Say("device type {type}, vendor {vendor}, product {product}, revision {revision}, serial {serial}",
			"type", fmt.Sprintf("0x%08X", f.DeviceType), "vendor", fmt.Sprintf("0x%X", f.Identity.VendorID), "product", fmt.Sprintf("0x%X", f.Identity.ProductCode),
			"revision", fmt.Sprintf("0x%X", f.Identity.Revision), "serial", fmt.Sprintf("0x%X", f.Identity.SerialNumber))
		if err := b.node(drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("NODE:%d", n), Name: name, HasChildren: true, Readable: true, Writable: true,
			WireType: pb.WireType_JSON}, desc), depth); err != nil {
			return err
		}
	}
	for _, p := range []struct {
		address, desc string
		w             pb.WireType
		write         bool
	}{
		{"HEARTBEAT", "Every node's heartbeat: its NMT state", pb.WireType_JSON, false},
		{"NMT", "NMT commands to every node (START, STOP, PRE_OPERATIONAL, RESET_NODE, RESET_COMMUNICATION)", pb.WireType_STRING, true},
		{"EMCY", "Every node's emergencies", pb.WireType_JSON, false},
		{"SYNC", "The SYNC on the bus: its counter; written, the gateway sends one", pb.WireType_UINT8, true},
		{"TIME", "The TIME on the bus; written, the gateway sends one (\"now\": its clock)", pb.WireType_DATETIME, true},
	} {
		if err := b.point("", p.address, p.address, p.desc, p.w, true, p.write, depth); err != nil {
			return err
		}
	}
	return b.node(&pb.BrowseNode{Address: "LSS", Name: "LSS", HasChildren: true, Description: "Layer setting services (CiA 305): node-IDs and bit timing of devices by their identity"}, depth)
}

// nodeChildren sends a node's points: its state and services, its objects, its PDOs, its drive and program.
func (b *browser) nodeChildren(parent string, n, depth int) error {
	c := b.c
	for _, p := range []struct {
		kind, desc string
		w          pb.WireType
		write      bool
	}{
		{"HEARTBEAT", "Its heartbeat: its NMT state", pb.WireType_STRING, false},
		{"NMT", "NMT commands to it", pb.WireType_STRING, true},
		{"EMCY", "Its emergencies", pb.WireType_JSON, false},
		{"GUARD", "Its state by node guarding", pb.WireType_STRING, false},
	} {
		if err := b.point(parent, fmt.Sprintf("%s:%d", p.kind, n), p.kind, p.desc, p.w, true, p.write, depth); err != nil {
			return err
		}
	}
	var dict *od.Dictionary
	if c.described(n) {
		dict, _, _ = c.eds.BuildDictionary(canopen.NodeID(n), eds.BuildOptions{Lenient: true})
	}
	isDrive := false
	if dict != nil {
		for _, o := range dict.Objects() {
			for _, v := range o.Subs {
				name := typeName(v.DataType)
				if name == "" || (len(o.Subs) > 1 && v.SubIndex == 0) {
					continue
				}
				label := o.Name
				if len(o.Subs) > 1 {
					label += " / " + v.Name
				}
				if err := b.point(parent, fmt.Sprintf("SDO:%d:0x%04X/%d:%s", n, o.Index, v.SubIndex, name), label, "", wireOf[name],
					v.Access.Readable(), v.Access.Writable(), depth); err != nil {
					return err
				}
			}
		}
		isDrive = dict.Object(indexControlword) != nil
	} else {
		for _, o := range standardObjects {
			if _, err := c.upload(b.ctx, n, n, o.index, o.sub); err != nil {
				continue
			}
			if err := b.point(parent, fmt.Sprintf("SDO:%d:0x%04X/%d:%s", n, o.index, o.sub, o.dataType), o.name, "", wireOf[o.dataType],
				true, o.writable, depth); err != nil {
				return err
			}
		}
		if dt, err := c.upload(b.ctx, n, n, 0x1000, 0); err == nil && len(dt) >= 2 {
			isDrive = binary.LittleEndian.Uint16(dt) == 402
		}
	}
	for _, transmit := range []bool{true, false} {
		for k := 1; k <= 512; k++ {
			if dict != nil && dict.Object(uint16(pdoCommIndex(transmit, k))) == nil {
				continue
			}
			if dict == nil && k > 4 {
				break
			}
			cfg, err := c.m.ReadPDO(b.ctx, canopen.NodeID(n), transmit, k)
			if err != nil {
				continue
			}
			c.mu.Lock()
			c.pdos[pdoKey{n, transmit, k}] = cfg
			c.mu.Unlock()
			desc := drv.Say("COB-ID {cobID}, transmission type {type}, {mapped} objects mapped", "cobID", fmt.Sprintf("0x%X", cfg.COBID.ID()),
				"type", cfg.TransmissionType, "mapped", len(cfg.Mapping))
			if !cfg.COBID.Valid() {
				desc = drv.Say("not in use")
			}
			if err := b.node(drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("%s:%d:CONFIG", pdoName(transmit, k), n), Name: pdoName(transmit, k), Parent: parent,
				HasChildren: len(cfg.Mapping) > 0, Readable: true, Writable: true, WireType: pb.WireType_JSON}, desc), depth); err != nil {
				return err
			}
		}
	}
	if isDrive {
		for _, d := range []struct {
			what string
			w    pb.WireType
		}{{"STATE", pb.WireType_STRING}, {"MODE", pb.WireType_STRING}, {"POSITION", pb.WireType_INT32}, {"VELOCITY", pb.WireType_INT32},
			{"TORQUE", pb.WireType_INT16}, {"FAULT", pb.WireType_UINT16}, {"HOME", pb.WireType_INT8}, {"HALT", pb.WireType_BOOL}} {
			if err := b.point(parent, fmt.Sprintf("DRIVE:%d:%s", n, d.what), "Drive "+strings.ToLower(d.what), "CiA 402", d.w, true, d.what != "FAULT", depth); err != nil {
				return err
			}
		}
	}
	if dict != nil && dict.Object(0x1F50) != nil {
		return b.point(parent, fmt.Sprintf("PROGRAM:%d", n), "Program download", "Written: the program's image (CiA 302-3)", pb.WireType_BYTES, false, true, depth)
	}
	return nil
}

// pdoCommIndex is a PDO's communication parameter's index (0x1400 + n - 1 for an RPDO, 0x1800 + n - 1 for a TPDO).
func pdoCommIndex(transmit bool, n int) int {
	if transmit {
		return 0x1800 + n - 1
	}
	return 0x1400 + n - 1
}

// mapped sends the objects a PDO maps, each a point by its object (its type the EDS's, else one of its length).
func (b *browser) mapped(parent string, p point, depth int) error {
	c := b.c
	cfg, err := c.pdoConfig(b.ctx, p.pdoKey())
	if err != nil {
		return err
	}
	var dict *od.Dictionary
	if c.described(p.node) {
		dict, _, _ = c.eds.BuildDictionary(canopen.NodeID(p.node), eds.BuildOptions{Lenient: true})
	}
	for _, e := range cfg.Mapping {
		if e.IsDummy() {
			continue
		}
		name, label := typeForBits(e), fmt.Sprintf("0x%04X/%d", e.Index, e.SubIndex)
		if dict != nil {
			if v, err := dict.Variable(e.Index, e.SubIndex); err == nil {
				if t := typeName(v.DataType); t != "" {
					name = t
				}
				label = v.Name
			}
		}
		if err := b.point(parent, fmt.Sprintf("%s:%d:0x%04X/%d:%s", pdoName(p.transmit, p.pdo), p.node, e.Index, e.SubIndex, name), label,
			fmt.Sprintf("%d bits", e.Bits), wireOf[name], true, !p.transmit, depth); err != nil {
			return err
		}
	}
	return nil
}

// typeForBits is the unsigned type of a mapping entry's length (a BOOLEAN for one bit).
func typeForBits(e pdo.Entry) string {
	switch {
	case e.Bits == 1:
		return "BOOLEAN"
	case e.Bits <= 64 && e.Bits%8 == 0:
		return fmt.Sprintf("UNSIGNED%d", e.Bits)
	}
	return "RECORD"
}

// discoverTimeout bounds a discovery's scan of each interface when the request sets none.
const discoverTimeout = 3 * time.Second

// Discover finds CANopen networks: each SocketCAN interface that is up and has nodes that answer a scan (SDO to every
// node-ID), or devices without a node-ID (LSS); its nodes are the description. Config {"interface"} scans that one.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var only struct {
		Interface string `json:"interface"`
	}
	if s := strings.TrimSpace(req.GetConfigJson()); s != "" {
		if err := json.Unmarshal([]byte(s), &only); err != nil {
			return fmt.Errorf("the discovery's settings: %w", err)
		}
	}
	list, err := canlink.Interfaces()
	if errors.Is(err, canbus.ErrUnsupported) {
		return errors.New("only Linux has SocketCAN interfaces to find")
	}
	if err != nil {
		return fmt.Errorf("listing the CAN interfaces: %w", err)
	}
	timeout := discoverTimeout
	if req.GetTimeoutMs() > 0 {
		timeout = time.Duration(req.GetTimeoutMs()) * time.Millisecond
	}
	for _, i := range list {
		if !i.Up || (only.Interface != "" && i.Name != only.Interface) {
			continue
		}
		desc, err := scanNetwork(ctx, i.Name, i.FD(), timeout)
		if err != nil || desc.Message == "" {
			continue
		}
		cfg, _ := json.Marshal(map[string]any{"interface": i.Name})
		if err := send(drv.Found(drv.Named(&pb.DiscoveredDevice{ConfigJson: string(cfg)}, drv.Say("CANopen on {interface}", "interface", i.Name)), desc, drv.Say("SDO scan"))); err != nil {
			return err
		}
	}
	return nil
}

// scanNetwork describes the CANopen nodes on an interface: those that answer SDO, and whether devices without a
// node-ID are there.
func scanNetwork(ctx context.Context, name string, fd bool, timeout time.Duration) (drv.Words, error) {
	frames := "classic"
	if fd {
		frames = "fd"
	}
	t, err := canlink.Transports.SocketCAN(name, frames)
	if err != nil {
		return drv.Words{}, err
	}
	b, err := canbus.NewBus(t, canbus.WithInterfaceName(name))
	if err != nil {
		_ = t.Close()
		return drv.Words{}, err
	}
	defer b.Close()
	m, err := master.New(b, master.WithScanOptions(sdo.WithTimeout(timeout/3)), master.WithScanParallelism(scanParallel))
	if err != nil {
		return drv.Words{}, err
	}
	defer m.Close()
	if err := m.Start(); err != nil {
		return drv.Words{}, err
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	found, _ := m.Scan(sctx, nil)
	var nodes []string
	for _, f := range found {
		nodes = append(nodes, fmt.Sprintf("%d (0x%X/0x%X)", f.Node, f.Identity.VendorID, f.Identity.ProductCode))
	}
	unset, err := m.LSS().IdentifyNonConfigured(sctx)
	unset = unset && err == nil
	list := strings.Join(nodes, ", ")
	switch {
	case len(nodes) > 0 && unset:
		return drv.Say("Nodes {nodes} (vendor/product), and devices without a node-ID (LSS)", "nodes", list), nil
	case len(nodes) > 0:
		return drv.Say("Nodes {nodes} (vendor/product)", "nodes", list), nil
	case unset:
		return drv.Say("Devices without a node-ID (LSS)"), nil
	}
	return drv.Words{}, nil
}
