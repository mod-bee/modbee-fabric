// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/otfabric/go-s7comm/model"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// The CPU's own points, read from its system status lists and block directory:
//
//	CPU:STATE        its operating state: its name as text, its code as a number, or {state, code}
//	CPU:PROTECTION   its protection level, 0 none to 3 full (a number, or text, or {level, name})
//	CPU:IDENTITY     order number, serial number, module and plant names, firmware ({…}, or JSON text)
//	CPU:DIAGNOSTICS  the diagnostic buffer, newest first ({total, entries: […]})
//	CPU:BLOCKS       how many blocks of each type it holds ({"OB": 3, "DB": 12, …})
//	CPU:PROGRAM      a short text that stays as it is while the CPU's program does (8F3A-21C0)
//	BLOCK:DB1        one block's directory entry: language, sizes, name, author, version, checksum
//	BLOCK:DB1:BODY   the block itself, uploaded (bytes)

func validateSystem(it *pb.Item, a Address) error {
	w := it.GetWireType()
	if drv.Count(it) > 1 {
		return fmt.Errorf("%s is one value", a.System)
	}
	ok := w == pb.WireType_JSON || w == pb.WireType_STRING
	switch {
	case strings.HasSuffix(a.System, ":BODY"):
		ok = w == pb.WireType_BYTES
	case a.System == "CPU:PROGRAM":
		ok = w == pb.WireType_STRING
	case a.System == "CPU:STATE" || a.System == "CPU:PROTECTION":
		ok = ok || numeric(w)
	}
	if !ok {
		return fmt.Errorf("%s does not read as %s", a.System, w)
	}
	return nil
}

// blockOf reads a BLOCK point's type and number.
func blockOf(s string) (model.BlockType, int) {
	name := strings.TrimSuffix(strings.TrimPrefix(s, "BLOCK:"), ":BODY")
	i := strings.IndexAny(name, "0123456789")
	n, _ := strconv.Atoi(name[i:])
	return blockTypes[name[:i]], n
}

func blockJSON(b model.BlockInfo) map[string]any {
	return map[string]any{
		"type": b.Type.String(), "number": b.Number, "language": b.Language.String(), "name": b.Name, "family": b.Family,
		"author": b.Author, "version": b.Version, "loadMemory": b.LoadMemory, "mc7Size": b.MC7Size,
		"localData": b.LocalData, "checksum": b.CheckSum,
	}
}

// as gives a structured reading as the point's wire type: the structure, or its JSON text.
func as(w pb.WireType, v any) (any, error) {
	if w == pb.WireType_JSON {
		return v, nil
	}
	b, err := json.Marshal(v)
	return string(b), err
}

func (c *conn) readSystem(ctx context.Context, a Address, it *pb.Item) (any, error) {
	w := it.GetWireType()
	switch a.System {
	case "CPU:STATE":
		st, err := c.cl.GetCPUState(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case numeric(w):
			return asWire(w, int64(st)), nil
		case w == pb.WireType_STRING:
			return st.String(), nil
		}
		return map[string]any{"state": st.String(), "code": int(st)}, nil
	case "CPU:PROTECTION":
		p, err := c.cl.GetProtectionLevel(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case numeric(w):
			return asWire(w, int64(p)), nil
		case w == pb.WireType_STRING:
			return p.String(), nil
		}
		return map[string]any{"level": int(p), "name": p.String()}, nil
	case "CPU:IDENTITY":
		d, err := c.cl.Identify(ctx)
		if err != nil {
			return nil, err
		}
		return as(w, map[string]any{
			"orderNumber": d.OrderNumber, "serialNumber": d.SerialNumber, "moduleName": d.ModuleName, "moduleType": d.ModuleType,
			"plantId": d.PlantID, "systemName": d.SystemName, "copyright": d.Copyright, "firmware": d.FWVersion,
			"hardware": d.HWVersion, "cpuType": d.CPUType, "cpuFamily": d.CPUFamily, "memoryCardSerial": d.MemoryCardSerial,
		})
	case "CPU:DIAGNOSTICS":
		d, err := c.cl.ReadDiagBuffer(ctx)
		if err != nil {
			return nil, err
		}
		entries := make([]map[string]any, len(d.Entries))
		for i, e := range d.Entries {
			entries[i] = map[string]any{"time": e.Timestamp, "eventId": e.EventID, "class": e.EventClass, "priority": e.Priority,
				"info1": e.Info1, "info2": e.Info2, "description": e.Description}
		}
		return as(w, map[string]any{"total": d.TotalCount, "entries": entries})
	case "CPU:BLOCKS":
		counts, err := c.cl.BlockCounts(ctx)
		if err != nil {
			return nil, err
		}
		out := map[string]int{}
		for t, n := range counts {
			out[t.String()] = n
		}
		return as(w, out)
	case "CPU:PROGRAM":
		return programOf(ctx, c.cl)
	}
	bt, n := blockOf(a.System)
	if strings.HasSuffix(a.System, ":BODY") {
		d, err := c.cl.UploadBlock(ctx, bt, n)
		if err != nil {
			return nil, err
		}
		return append([]byte{}, d.Data...), nil
	}
	info, err := c.cl.GetBlockInfo(ctx, bt, n)
	if err != nil {
		return nil, err
	}
	return as(w, blockJSON(*info))
}

// Browse lists what the CPU says it holds: under "CPU" its own points; under "DB" each data block as its bytes
// (%DB5.DBB0, as many as the block holds) — S7comm carries no symbols, so a block's layout is the PLC program's; under
// "BLOCKS" every block's directory entry.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	depth := max(int(req.GetDepth()), 1)
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 5000
	}
	sent := 0
	emit := func(n *pb.BrowseNode) error {
		if sent >= limit {
			return nil
		}
		sent++
		return send(n)
	}
	var walk func(from string, d int) error
	walk = func(from string, d int) error {
		nodes, err := c.children(ctx, from)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if err := emit(n); err != nil {
				return err
			}
			if n.GetHasChildren() && d < depth {
				if err := walk(n.GetAddress(), d+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(strings.ToUpper(strings.TrimSpace(req.GetFrom())), 1)
}

func (c *conn) children(ctx context.Context, from string) ([]*pb.BrowseNode, error) {
	switch from {
	case "":
		return []*pb.BrowseNode{
			{Address: "CPU", Name: "CPU", HasChildren: true, Description: "The CPU's state, protection, identity, diagnostic buffer and block counts"},
			{Address: "DB", Name: "Data blocks", HasChildren: true, Description: "Each data block as its bytes"},
			{Address: "BLOCKS", Name: "Blocks", HasChildren: true, Description: "Each block's directory entry"},
		}, nil
	case "CPU":
		var out []*pb.BrowseNode
		for _, p := range []struct {
			name string
			w    pb.WireType
			desc string
		}{
			{"STATE", pb.WireType_STRING, "Operating state: RUN, STOP, STARTUP, HOLD"},
			{"PROTECTION", pb.WireType_UINT8, "Protection level: 0 none, 1 read, 2 read/write, 3 full"},
			{"IDENTITY", pb.WireType_JSON, "Order number, serial number, module and plant names, firmware"},
			{"DIAGNOSTICS", pb.WireType_JSON, "The diagnostic buffer, newest first"},
			{"BLOCKS", pb.WireType_JSON, "How many blocks of each type the CPU holds"},
			{"PROGRAM", pb.WireType_STRING, "Which program it runs: another text once the program was changed"},
		} {
			out = append(out, &pb.BrowseNode{Address: "CPU:" + p.name, Name: p.name, Parent: "CPU", Readable: true, WireType: p.w, Count: 1, Description: p.desc})
		}
		return out, nil
	case "DB", "BLOCKS":
		blocks, err := c.blocks(ctx, from == "DB")
		if err != nil {
			return nil, err
		}
		var out []*pb.BrowseNode
		for _, b := range blocks {
			desc := strings.TrimSpace(fmt.Sprintf("%s %s %s", b.Name, b.Family, b.Version))
			if from == "BLOCKS" {
				out = append(out, &pb.BrowseNode{Address: fmt.Sprintf("BLOCK:%s%d", b.Type, b.Number), Name: fmt.Sprintf("%s%d", b.Type, b.Number),
					Parent: from, Readable: true, WireType: pb.WireType_JSON, Count: 1, Description: desc})
				continue
			}
			size := min(b.MC7Size, pointBytes)
			if size <= 0 {
				continue
			}
			out = append(out, drv.Described(&pb.BrowseNode{Address: fmt.Sprintf("%%DB%d.DBB0", b.Number), Name: fmt.Sprintf("DB%d", b.Number), Parent: from,
				Readable: true, Writable: true, WireType: pb.WireType_UINT8, Count: uint32(size)}, drv.Say("{bytes} bytes {block}", "bytes", b.MC7Size, "block", desc)))
		}
		return out, nil
	}
	return nil, nil // a point has nothing under it
}

// byNumber puts blocks in the order of their types and numbers.
func byNumber(list []model.BlockInfo) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Type != list[j].Type {
			return list[i].Type < list[j].Type
		}
		return list[i].Number < list[j].Number
	})
}

// blocks lists the CPU's blocks (only its data blocks when dbOnly), each with its directory entry when the CPU gives it.
func (c *conn) blocks(ctx context.Context, dbOnly bool) ([]model.BlockInfo, error) {
	var list []model.BlockInfo
	var err error
	if dbOnly {
		list, err = c.cl.ListBlocks(ctx, model.BlockDB)
	} else {
		list, err = c.cl.ListAllBlocks(ctx)
	}
	if err != nil && len(list) == 0 {
		return nil, err
	}
	byNumber(list)
	for i, b := range list {
		if info, err := c.cl.GetBlockInfo(ctx, b.Type, b.Number); err == nil && info != nil {
			list[i] = *info
		}
	}
	return list, nil
}
