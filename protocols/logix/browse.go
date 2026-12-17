// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package logix

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/otfabric/go-ethernetip/cip"
	ablogix "github.com/otfabric/go-ethernetip/logix"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Browse walks the controller's tags one level at a time: from the top, its controller tags and programs (and the I/O
// images of an I/O connection); from a program, its tags; from a structure, its members; from an array, its
// elements. A CIP device that is not a controller offers its Identity object and its I/O images.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.TrimSpace(req.GetFrom())
	limit := int(req.GetLimit())
	sent := 0
	emit := func(n *pb.BrowseNode) error {
		if limit > 0 && sent >= limit {
			return errEnough
		}
		sent++
		return send(n)
	}
	err := c.browse(ctx, from, emit)
	if err == errEnough {
		return nil
	}
	return err
}

var errEnough = fmt.Errorf("enough nodes")

func (c *conn) browse(ctx context.Context, from string, emit func(*pb.BrowseNode) error) error {
	switch {
	case strings.HasPrefix(from, "eds:"):
		return c.browseEDS(from, emit)
	case from == "":
		if err := c.browseIO(emit); err != nil {
			return err
		}
		if err := c.browseEDS("", emit); err != nil {
			return err
		}
		if c.cfg.Controller == "device" {
			return browseIdentity(emit)
		}
		return c.browseScope(ctx, "", emit)
	case program.MatchString(from+".") && !strings.Contains(from, "."):
		return c.browseScope(ctx, from, emit)
	case ioAddr.MatchString(from), strings.HasPrefix(from, "@"):
		return nil
	}
	sh, err := c.shapeOf(ctx, from)
	if err != nil {
		return err
	}
	if len(sh.dims) > 0 {
		return c.browseElements(ctx, from, sh, emit)
	}
	if !sh.typ.IsStruct() {
		return nil
	}
	t, err := c.tags.Template(ctx, sh.typ.Template())
	if err != nil {
		return err
	}
	if _, ok := textLike(t); ok {
		return nil
	}
	for _, m := range t.Members {
		if m.Hidden() {
			continue
		}
		ms := shape{typ: m.Type}
		if n := memberCount(m); n > 1 || m.Type.Dims() > 0 {
			ms.dims = []uint32{uint32(n)}
		}
		if err := c.emitTag(ctx, from+"."+m.Name, m.Name, from, ms, emit); err != nil {
			return err
		}
	}
	return nil
}

// browseScope lists the tags of a scope: the controller's (with its programs) or a program's.
func (c *conn) browseScope(ctx context.Context, scope string, emit func(*pb.BrowseNode) error) error {
	tags, err := c.list(ctx, scope)
	if err != nil {
		return err
	}
	for _, t := range tags {
		name := t.Name
		low := strings.ToLower(name)
		switch {
		case scope == "" && strings.HasPrefix(low, "program:"):
			// A program is listed with the system bit, as the controller's own entries are.
			if err := emit(&pb.BrowseNode{Address: name, Name: name[len("program:"):], HasChildren: true, Description: "Program"}); err != nil {
				return err
			}
			continue
		case t.Type.IsSystem() || strings.HasPrefix(name, "__"), scope == "" && systemScope(low):
			continue
		}
		short := strings.TrimPrefix(name, scope+".")
		if err := c.emitTag(ctx, name, short, scope, tagShape(t), emit); err != nil {
			return err
		}
	}
	return nil
}

// systemScope: the controller's own entries in its tag list that are not tags (tasks, routines, the I/O map).
func systemScope(low string) bool {
	for _, p := range []string{"map:", "task:", "routine:", "cxn:", "udi:", "udt:"} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// emitTag sends one tag, member or element: what it reads as, and whether it has anything under it.
func (c *conn) emitTag(ctx context.Context, address, name, parent string, sh shape, emit func(*pb.BrowseNode) error) error {
	n := &pb.BrowseNode{Address: address, Name: name, Parent: parent, Readable: true, Writable: true, Count: uint32(sh.elements())}
	what := ""
	switch {
	case sh.typ.IsStruct():
		t, err := c.tags.Template(ctx, sh.typ.Template())
		if err != nil {
			return err
		}
		what = t.Name
		n.WireType, n.HasChildren = pb.WireType_JSON, true
		if _, ok := textLike(t); ok {
			n.HasChildren = false
			if t.Size == ablogix.StringSize {
				n.WireType = pb.WireType_STRING
			}
		}
	case sh.typ.Atomic() == cip.TypeBOOL:
		what, n.WireType = "BOOL", pb.WireType_BOOL
	default:
		w, ok := wireOf[sh.typ.Atomic()]
		if !ok {
			return nil // a type no point reads (a system type)
		}
		what, n.WireType = sh.typ.Atomic().String(), w
	}
	if len(sh.dims) > 0 {
		n.HasChildren = true
		ds := make([]string, len(sh.dims))
		for i, d := range sh.dims {
			ds[i] = fmt.Sprint(d)
		}
		what += "[" + strings.Join(ds, ",") + "]"
	}
	n.Description = what
	return emit(n)
}

// browseElements lists an array's elements (as many as the browse takes), each index in its own dimension.
func (c *conn) browseElements(ctx context.Context, from string, sh shape, emit func(*pb.BrowseNode) error) error {
	el := shape{typ: sh.typ}
	for i := 0; i < sh.elements(); i++ {
		idx := make([]string, len(sh.dims))
		rest := i
		for d := len(sh.dims) - 1; d >= 0; d-- {
			idx[d] = fmt.Sprint(rest % int(sh.dims[d]))
			rest /= int(sh.dims[d])
		}
		a := from + "[" + strings.Join(idx, ",") + "]"
		if err := c.emitTag(ctx, a, a[strings.LastIndex(a, ".")+1:], from, el, emit); err != nil {
			return err
		}
	}
	return nil
}

// browseIO offers the I/O images of an I/O connection: each whole, as octets, and their run/idle flags.
func (c *conn) browseIO(emit func(*pb.BrowseNode) error) error {
	cfg := c.ioCfg
	if cfg == nil {
		return nil
	}
	for _, n := range []*pb.BrowseNode{
		drv.Described(&pb.BrowseNode{Address: "I:0", Name: "Input image", Readable: true, WireType: pb.WireType_BYTES, Count: uint32(cfg.InputSize)},
			drv.Say("Assembly {instance}, {octets} octets (T->O)", "instance", cfg.InputInstance, "octets", cfg.InputSize)),
		{Address: "I:run", Name: "Input run/idle", Readable: true, WireType: pb.WireType_BOOL, Count: 1, Description: "The device's run/idle flag (a run/idle input format)"},
		drv.Described(&pb.BrowseNode{Address: "O:0", Name: "Output image", Readable: true, Writable: true, WireType: pb.WireType_BYTES, Count: uint32(cfg.OutputSize)},
			drv.Say("Assembly {instance}, {octets} octets (O->T)", "instance", cfg.OutputInstance, "octets", cfg.OutputSize)),
		{Address: "O:run", Name: "Output run/idle", Readable: true, Writable: true, WireType: pb.WireType_BOOL, Count: 1, Description: "Run (true) or idle: what the outputs tell the device"},
	} {
		if n.WireType == pb.WireType_BYTES && n.Count == 0 {
			continue
		}
		if err := emit(n); err != nil {
			return err
		}
	}
	return nil
}

// browseIdentity offers a CIP device's Identity object (class 1, instance 1).
func browseIdentity(emit func(*pb.BrowseNode) error) error {
	for _, a := range []struct {
		attr int
		name string
		w    pb.WireType
	}{
		{1, "Vendor ID", pb.WireType_UINT16}, {2, "Device type", pb.WireType_UINT16}, {3, "Product code", pb.WireType_UINT16},
		{4, "Revision", pb.WireType_BYTES}, {5, "Status", pb.WireType_UINT16}, {6, "Serial number", pb.WireType_UINT32},
		{7, "Product name", pb.WireType_STRING},
	} {
		n := &pb.BrowseNode{Address: fmt.Sprintf("@1/1/%d", a.attr), Name: a.name, Readable: true, WireType: a.w, Count: 1, Description: "Identity object"}
		if a.w == pb.WireType_BYTES {
			n.Count = 2
		}
		if err := emit(n); err != nil {
			return err
		}
	}
	return emit(&pb.BrowseNode{Address: "@reset", Name: "Reset", Readable: true, Writable: true, WireType: pb.WireType_STRING, Count: 1,
		Description: "Write restart (0: as a power cycle) or factory-defaults (1): the device restarts"})
}

// browseEDS offers what the connection's EDS describes: from the top, its parameters, assemblies and connections;
// under each, its entries.
func (c *conn) browseEDS(from string, emit func(*pb.BrowseNode) error) error {
	e := c.eds
	if e == nil {
		return nil
	}
	switch from {
	case "":
		for _, g := range []struct{ addr, name, desc string }{
			{"eds:parameters", "EDS parameters", fmt.Sprintf("%d parameters of %s", len(e.params), e.device.ProductName)},
			{"eds:assemblies", "EDS assemblies", fmt.Sprintf("%d assemblies", len(e.byNumber))},
			{"eds:connections", "EDS connections", fmt.Sprintf("%d I/O connections", len(e.conns))},
		} {
			if err := emit(&pb.BrowseNode{Address: g.addr, Name: g.name, HasChildren: true, Description: g.desc}); err != nil {
				return err
			}
		}
	case "eds:parameters":
		for _, n := range e.order {
			p := e.params[n]
			w, count := paramWire(p)
			if len(p.Enum) > 0 && count == 1 {
				w = pb.WireType_STRING
			}
			if err := emit(&pb.BrowseNode{Address: fmt.Sprintf("@Param%d", n), Name: p.Name, Parent: from, Readable: true, Writable: !readOnly(p),
				WireType: w, Count: uint32(count), Description: describeParam(p)}); err != nil {
				return err
			}
		}
	case "eds:assemblies":
		nums := make([]int, 0, len(e.byNumber))
		for n := range e.byNumber {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		for _, n := range nums {
			a := e.byNumber[n]
			inst, ok := a.Instance()
			if !ok || a.Size == 0 {
				continue
			}
			if err := emit(drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("@4/%d/3", inst), Name: a.Name, Parent: from, Readable: true, Writable: true,
				WireType: pb.WireType_BYTES, Count: uint32(a.Size)}, drv.Say("Assembly {instance}, {octets} octets", "instance", inst, "octets", a.Size))); err != nil {
				return err
			}
		}
	case "eds:connections":
		for _, k := range e.conns {
			cfg, ot, to, _ := points(k)
			ots, _ := e.value(k.OTSize)
			tos, _ := e.value(k.TOSize)
			rpi, _ := e.value(k.TORPI)
			if err := emit(drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("eds:connection/%d", k.Number), Name: k.Name, Parent: from}, drv.Say("Class {class}: configuration {configuration}, output {output} ({outputOctets} octets), input {input} ({inputOctets} octets), RPI {rpi} ms — EDS connection {number}",
				"class", k.Class(), "configuration", cfg, "output", ot, "outputOctets", ots, "input", to, "inputOctets", tos, "rpi", float64(rpi)/1000, "number", k.Number))); err != nil {
				return err
			}
		}
	}
	return nil
}
