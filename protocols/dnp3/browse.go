// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-dnp3/app"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Subscribe passes every report of these items on as it arrives (with what is known now first). What the outstation
// does not report by itself (attributes, files, deadbands, the gateway's own statistics, operations) is read at the
// subscription's period.
func (c *conn) Subscribe(ctx context.Context, items []*pb.Item, periodMs uint32, send func([]*pb.Value)) (func(), error) {
	byKey := map[string][]*pb.Item{}
	var polled []*pb.Item
	for _, it := range items {
		a, err := parse(it.GetAddress())
		if err != nil {
			continue
		}
		if a.op != "" || a.path != "" || a.long == "attribute" || kinds[a.long].polled {
			polled = append(polled, it)
			continue
		}
		byKey[a.key()] = append(byKey[a.key()], it)
	}
	c.mu.Lock()
	id := c.next
	c.next++
	c.listeners[id] = func(k string, r report) {
		var vals []*pb.Value
		for _, it := range byKey[k] {
			vals = append(vals, value(it, r))
		}
		if len(vals) > 0 {
			send(vals)
		}
	}
	var now []*pb.Value
	for k, its := range byKey {
		if r, ok := c.last[k]; ok {
			for _, it := range its {
				now = append(now, value(it, r))
			}
		}
	}
	c.mu.Unlock()
	if len(now) > 0 {
		send(now)
	}
	pctx, cancel := context.WithCancel(context.Background())
	if len(polled) > 0 {
		period := time.Duration(max(periodMs, 100)) * time.Millisecond
		go func() {
			t := time.NewTicker(period)
			defer t.Stop()
			for {
				rctx, rcancel := context.WithTimeout(pctx, period+c.timeout())
				if vs, err := c.Read(rctx, polled); err == nil {
					send(vs)
				}
				rcancel()
				select {
				case <-pctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	return func() {
		cancel()
		c.mu.Lock()
		delete(c.listeners, id)
		c.mu.Unlock()
	}, nil
}

// Browse walks what the outstation has: its points by type (those it reported), its device attributes, its files,
// and the operations a point can run.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.TrimSpace(req.GetFrom())
	folder := func(addr, name, desc string) error {
		return send(&pb.BrowseNode{Address: addr, Name: name, Parent: from, HasChildren: true, Description: desc})
	}
	switch {
	case from == "":
		for _, f := range [][3]string{{"points", "Points", "The points the outstation reported"},
			{"attributes", "Device attributes", "What the outstation says about itself (group 0)"},
			{"directory:/", "Files", "The outstation's file system"}, {"operations", "Operations", "Functions a point runs when written"}} {
			if err := folder(f[0], f[1], f[2]); err != nil {
				return err
			}
		}
		return nil
	case from == "points":
		for _, long := range c.reportedTypes() {
			if err := folder("points/"+long, kindNames[long], ""); err != nil {
				return err
			}
		}
		return nil
	case strings.HasPrefix(from, "points/"):
		return c.browsePoints(strings.TrimPrefix(from, "points/"), from, send)
	case from == "attributes":
		return c.browseAttributes(ctx, from, send)
	case from == "operations":
		ops := make([]string, 0, len(operations))
		for op := range operations {
			ops = append(ops, op)
		}
		sort.Strings(ops)
		for _, op := range append(ops, "freeze:counter", "freeze-clear:counter", "freeze:analog-input", "freeze-at-time:counter") {
			a, _ := parse(op)
			if err := send(&pb.BrowseNode{Address: op, Name: op, Parent: from, Readable: true, Writable: true, WireType: a.wires()[0]}); err != nil {
				return err
			}
		}
		return nil
	case strings.HasPrefix(from, "directory:"):
		return c.browseFiles(ctx, strings.TrimPrefix(from, "directory:"), from, send)
	}
	return fmt.Errorf("%q is not a folder of this outstation", from)
}

// reportedTypes: the point types the outstation has reported, in the order the standard lists them.
func (c *conn) reportedTypes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]bool{}
	for k := range c.last {
		if i := strings.IndexByte(k, ':'); i > 0 {
			if long, ok := byShort[k[:i]]; ok {
				seen[long] = true
			}
		}
	}
	var out []string
	for long := range seen {
		out = append(out, long)
	}
	sort.Slice(out, func(i, j int) bool { return groupOf(out[i]) < groupOf(out[j]) })
	return out
}

func groupOf(long string) int {
	if g := kinds[long].group; g != 0 {
		return int(g)
	}
	return 200
}

func (c *conn) browsePoints(long, from string, send func(*pb.BrowseNode) error) error {
	kd, ok := kinds[long]
	if !ok {
		return fmt.Errorf("%q is not a point type", long)
	}
	c.mu.Lock()
	var idx []int
	vals := map[int]report{}
	for k, r := range c.last {
		if strings.HasPrefix(k, kd.short+":") {
			if n, err := strconv.Atoi(k[len(kd.short)+1:]); err == nil {
				idx = append(idx, n)
				vals[n] = r
			}
		}
	}
	c.mu.Unlock()
	sort.Ints(idx)
	for _, n := range idx {
		addr := fmt.Sprintf("%s:%d", long, n)
		shown := coerce(vals[n].value, kd.wires[0])
		if shown == nil {
			shown = vals[n].value
		}
		if err := send(&pb.BrowseNode{Address: addr, Name: addr, Parent: from, Readable: true, Writable: kd.write != readOnly,
			WireType: kd.wires[0], Description: fmt.Sprintf("%v", shown)}); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) browseAttributes(ctx context.Context, from string, send func(*pb.BrowseNode) error) error {
	list, err := c.m.ReadAttributes(ctx, app.AttrListOfVariations)
	if err != nil {
		return fmt.Errorf("the outstation's list of attributes: %w", err)
	}
	entries, err := list[app.AttrListOfVariations].List()
	if err != nil {
		return err
	}
	all, _ := c.m.ReadAttributes(ctx, app.AttrAllAttributes)
	for _, e := range entries {
		if e.Variation == 0 || e.Variation > 253 {
			continue
		}
		addr := fmt.Sprintf("attribute:%d", e.Variation)
		w, desc := pb.WireType_STRING, ""
		if a, ok := all[e.Variation]; ok {
			w = attrWireOf(a.Type)
			desc = fmt.Sprintf("%v", attrValue(a))
		}
		if err := send(&pb.BrowseNode{Address: addr, Name: attributeName(e.Variation), Parent: from, Readable: true, Writable: e.Writable,
			WireType: w, Description: desc}); err != nil {
			return err
		}
	}
	return nil
}

func attrWireOf(t app.AttrType) pb.WireType {
	switch t {
	case app.AttrUnsignedInt:
		return pb.WireType_UINT32
	case app.AttrSignedInt:
		return pb.WireType_INT32
	case app.AttrFloat:
		return pb.WireType_FLOAT64
	case app.AttrTime:
		return pb.WireType_DATETIME
	case app.AttrList:
		return pb.WireType_JSON
	case app.AttrOctetString, app.AttrBitString:
		return pb.WireType_BYTES
	}
	return pb.WireType_STRING
}

// attributeName: the standard's name of an attribute of set 0, where the browse shows it.
func attributeName(v uint8) string {
	names := map[uint8]string{252: "Manufacturer", 250: "Product name and model", 249: "Subset and conformance", 248: "Serial number",
		247: "Device name", 246: "User id", 245: "Location", 243: "Hardware version", 242: "Software version",
		241: "Largest fragment received", 240: "Largest fragment sent", 239: "Binary inputs", 233: "Analog inputs", 229: "Counters",
		224: "Binary outputs", 221: "Analog outputs", 209: "Secure Authentication version", 210: "Security statistics"}
	if n, ok := names[v]; ok {
		return fmt.Sprintf("%s (%d)", n, v)
	}
	return fmt.Sprintf("Attribute %d", v)
}

func (c *conn) browseFiles(ctx context.Context, dir, from string, send func(*pb.BrowseNode) error) error {
	c.files.Lock()
	defer c.files.Unlock()
	o, err := c.fileOptions(ctx)
	if err != nil {
		return err
	}
	ds, err := c.m.ListDirectory(ctx, dir, o)
	if err != nil {
		return fmt.Errorf("the outstation's directory %s: %w", dir, err)
	}
	for _, d := range ds {
		p := path.Join(dir, d.Name)
		if strings.HasPrefix(d.Name, "/") {
			p = d.Name
		}
		n := drv.Described(&pb.BrowseNode{Address: "file:" + p, Name: d.Name, Parent: from, Readable: true, Writable: true, WireType: pb.WireType_STRING}, drv.Say("{octets} octets", "octets", d.Size))
		if d.Type == app.FileTypeDirectory {
			n = &pb.BrowseNode{Address: "directory:" + p, Name: d.Name, Parent: from, HasChildren: true, Readable: true, WireType: pb.WireType_JSON}
		}
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}
