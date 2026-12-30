// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/otfabric/go-ads/adscodec"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

var errEnough = errors.New("enough nodes")

// tree is the PLC's variables, by the program or the list of global variables they are in.
type tree struct {
	mark  string
	types *adscodec.Types
	roots []string
	under map[string][]adscodec.Symbol // by the root, in lower case
	all   map[string]adscodec.Symbol   // by the name, in lower case
}

// hidden: lists every TwinCAT program has of its own.
func hidden(root string) bool {
	low := strings.ToLower(root)
	return strings.HasPrefix(low, "twincat_") || low == "global_version" || low == "constants"
}

// symbols reads the PLC's variables, once for each program it runs.
func (c *conn) symbols(ctx context.Context) (*tree, error) {
	t, err := c.table(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	had := c.tree
	c.mu.Unlock()
	mark := t.Revision().String()
	if had != nil && had.mark == mark {
		return had, nil
	}
	list, err := c.dev.Symbols(ctx)
	if err != nil {
		return nil, err
	}
	out := &tree{mark: mark, types: t.Table(), under: map[string][]adscodec.Symbol{}, all: map[string]adscodec.Symbol{}}
	for _, s := range list {
		root, _, ok := strings.Cut(s.Name, ".")
		if !ok || hidden(root) {
			continue
		}
		key := strings.ToLower(root)
		if _, known := out.under[key]; !known {
			out.roots = append(out.roots, root)
		}
		out.under[key] = append(out.under[key], s)
		out.all[strings.ToLower(s.Name)] = s
	}
	slices.SortFunc(out.roots, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	c.mu.Lock()
	c.tree = out
	c.mu.Unlock()
	return out, nil
}

// Browse walks the PLC's variables one level at a time: from the top its programs and lists of global variables, from
// one of those its variables, from a structure its members, from an array its elements.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	limit, sent := int(req.GetLimit()), 0
	emit := func(n *pb.BrowseNode) error {
		if limit > 0 && sent >= limit {
			return errEnough
		}
		sent++
		return send(n)
	}
	err := c.browse(ctx, strings.TrimSpace(req.GetFrom()), emit)
	switch {
	case errors.Is(err, errEnough):
		return nil
	case err != nil && c.down(err) && c.line.cl.Err() != nil:
		return c.failure(err)
	}
	return err
}

func (c *conn) browse(ctx context.Context, from string, emit func(*pb.BrowseNode) error) error {
	if from == "" {
		for _, n := range []*pb.BrowseNode{
			{Address: "@state", Name: "PLC state", Readable: true, WireType: pb.WireType_STRING, Count: 1, Description: "What the PLC does: Run, Stop"},
			{Address: "@program", Name: "Program", Readable: true, WireType: pb.WireType_STRING, Count: 1, Description: "Which program it runs: another text once the program was changed"},
		} {
			if err := emit(n); err != nil {
				return err
			}
		}
	}
	t, err := c.symbols(ctx)
	if err != nil {
		return err
	}
	if from == "" {
		for _, r := range t.roots {
			name, at := r, r
			if r == "" { // the global variables of TwinCAT 2 have no list
				name, at = "Global variables", "."
			}
			if err := emit(&pb.BrowseNode{Address: at, Name: name, HasChildren: true}); err != nil {
				return err
			}
		}
		return nil
	}
	if list, ok := t.under[strings.ToLower(strings.TrimSuffix(from, "."))]; ok {
		root := strings.TrimSuffix(from, ".")
		for _, s := range list {
			// A program's symbols may hold the parts of one of them too, which are listed under it.
			if _, nested := t.parent(s.Name); nested {
				continue
			}
			if err := t.emit(s, s.Name[len(root)+1:], from, emit); err != nil {
				return err
			}
		}
		return nil
	}
	s, ok := t.find(from)
	if !ok {
		return fmt.Errorf("the PLC has no variable %s", from)
	}
	for part := range t.types.Children(s) {
		if err := t.emit(part, strings.TrimPrefix(part.Name[len(s.Name):], "."), from, emit); err != nil {
			return err
		}
	}
	return nil
}

// parent is the listed variable a listed one is a part of.
func (t *tree) parent(name string) (string, bool) {
	low := strings.ToLower(name)
	for i := len(low) - 1; i > 0; i-- {
		if low[i] != '.' && low[i] != '[' {
			continue
		}
		if p, ok := t.all[low[:i]]; ok {
			return p.Name, true
		}
	}
	return "", false
}

// find is a variable by its name: listed itself, or a part of one that is.
func (t *tree) find(name string) (adscodec.Symbol, bool) {
	if s, ok := t.all[strings.ToLower(name)]; ok {
		return s, true
	}
	i := strings.LastIndexAny(name, ".[")
	if i <= 0 {
		return adscodec.Symbol{}, false
	}
	up, ok := t.find(name[:i])
	if !ok {
		return up, false
	}
	return t.types.Child(up, name[i:])
}

// wires: the wire type each elementary type is a tag of.
var wires = map[string]pb.WireType{
	"BOOL": pb.WireType_BOOL, "BIT": pb.WireType_BOOL, "SINT": pb.WireType_INT8, "USINT": pb.WireType_UINT8, "BYTE": pb.WireType_UINT8,
	"INT": pb.WireType_INT16, "UINT": pb.WireType_UINT16, "WORD": pb.WireType_UINT16, "DINT": pb.WireType_INT32,
	"UDINT": pb.WireType_UINT32, "DWORD": pb.WireType_UINT32, "LINT": pb.WireType_INT64, "ULINT": pb.WireType_UINT64,
	"LWORD": pb.WireType_UINT64, "REAL": pb.WireType_FLOAT32, "LREAL": pb.WireType_FLOAT64, "TIME": pb.WireType_UINT32,
	"LTIME": pb.WireType_UINT64,
}

func wireOf(el string) (pb.WireType, bool) {
	switch {
	case isText(el), isTimeOfDay(el):
		return pb.WireType_STRING, true
	case isDated(el):
		return pb.WireType_DATETIME, true
	}
	w, ok := wires[strings.ToUpper(el)]
	return w, ok
}

// emit sends a variable: what it reads as, and whether it has anything under it.
func (t *tree) emit(s adscodec.Symbol, name, parent string, emit func(*pb.BrowseNode) error) error {
	typ := referred(s)
	if up := strings.ToUpper(typ); strings.HasPrefix(up, "POINTER TO") || up == "PVOID" || s.Size == 0 || s.Flags&adscodec.SymbolFlagInterfacePointer != 0 {
		return nil
	}
	n := &pb.BrowseNode{Address: s.Name, Name: name, Parent: parent, Readable: true, Writable: s.Flags&adscodec.SymbolFlagReadOnly == 0,
		Count: 1, Description: typ, WireType: pb.WireType_JSON}
	if note := strings.TrimSpace(s.Comment); note != "" {
		n.Description = note + " (" + typ + ")"
	}
	dims, of, array := bounds(typ)
	el, count := typ, 1
	if array {
		el, count = of, elementsOf(dims)
	}
	if e := elementary(el, s.DataType, int(s.Size)/max(count, 1)); e != "" {
		w, ok := wireOf(e)
		if !ok {
			return nil
		}
		// An array of several dimensions, or a long one, is a list as JSON.
		if !array || len(dims) == 1 && count <= maxCount {
			n.WireType, n.Count = w, uint32(count)
		}
		n.HasChildren = array
		n.ValueTexts = t.texts(el)
	} else {
		n.HasChildren = false
		for range t.types.Children(s) {
			n.HasChildren = true
			break
		}
		if !n.HasChildren {
			return nil // nothing the PLC says how to read
		}
	}
	return emit(n)
}

// texts are an enumeration's values in words.
func (t *tree) texts(typ string) *pb.ValueTexts {
	d, ok := t.types.Lookup(typ)
	if !ok || len(d.Enum) == 0 {
		return nil
	}
	out := &pb.ValueTexts{Mode: "value"}
	for _, e := range d.Enum {
		out.Entries = append(out.Entries, &pb.ValueText{Value: fmt.Sprint(e.Value), Text: e.Name})
	}
	return out
}

var _ drv.Browser = (*conn)(nil)
