// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"fmt"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// maxParts: how deep a written structure goes.
const maxParts = 16

// send is the octets for one variable, of the item at `of`.
type send struct {
	of   int
	name string
	data []byte
}

// Write writes items in their order. An array is written whole, in one piece; of a structure the members that are
// given, each by its own name, so that the PLC keeps what it writes to the others meanwhile.
func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	errs := make([]error, len(items))
	points := make([]point, len(items))
	values := make([]any, len(items))
	var names []string
	for i, w := range items {
		p, err := parse(w.GetItem())
		if err == nil {
			values[i], err = drv.FromValue(w.GetValue())
		}
		if err == nil && (p.kind == atState || p.kind == atProgram) {
			err = errReadOnly
		}
		points[i], errs[i] = p, err
		if err == nil && p.kind == atSymbol {
			names = append(names, p.names()...)
		}
	}
	// The program is looked at first: a value is never laid out by the types of the one before.
	if len(names) > 0 {
		if err := c.same(ctx); err != nil {
			return nil, err
		}
		if err := c.open(ctx, names); err != nil {
			return nil, err
		}
	}
	var out []send
	for i, p := range points {
		if errs[i] != nil {
			continue
		}
		if p.kind == atDirect {
			errs[i] = c.writeDirect(ctx, p, values[i])
			if errs[i] != nil && c.line.cl.Err() != nil {
				return nil, c.failure(c.line.cl.Err())
			}
			continue
		}
		s, err := c.sends(ctx, i, p, values[i])
		if err != nil {
			errs[i] = err
			continue
		}
		out = append(out, s...)
	}
	if err := c.sendAll(ctx, out, errs); err != nil {
		return nil, err
	}
	res := make([]*pb.WriteStatus, len(items))
	for i, w := range items {
		res[i] = &pb.WriteStatus{ItemId: w.GetItem().GetItemId(), Ok: errs[i] == nil}
		if errs[i] != nil {
			res[i].Error = worded(errs[i], points[i].name)
		}
	}
	return res, nil
}

// same looks whether the PLC still runs the program the open variables are of, and drops them when it does not.
func (c *conn) same(ctx context.Context) error {
	if c.marked() == "" {
		return nil // nothing is open
	}
	m, err := c.readMark(ctx)
	if err != nil {
		return err
	}
	if m != c.marked() {
		c.drop(nil, true)
	}
	return nil
}

// sends are the variables an item writes.
func (c *conn) sends(ctx context.Context, of int, p point, v any) ([]send, error) {
	names := p.names()
	if len(names) > 1 {
		list, ok := v.([]any)
		if !ok || len(list) != len(names) {
			return nil, fmt.Errorf("%s: write a list of %d values", p.name, len(names))
		}
		var out []send
		for i, n := range names {
			s, err := c.sendsOf(ctx, of, n, list[i], 0)
			if err != nil {
				return nil, err
			}
			out = append(out, s...)
		}
		return out, nil
	}
	return c.sendsOf(ctx, of, p.name, v, 0)
}

func (c *conn) sendsOf(ctx context.Context, of int, name string, v any, depth int) ([]send, error) {
	h := c.get(name)
	if h == nil {
		if err := c.open(ctx, []string{name}); err != nil {
			return nil, err
		}
		if h = c.get(name); h == nil {
			return nil, errChanged
		}
	}
	if h.h == nil {
		return nil, h.err
	}
	if h.sym.Flags&adscodec.SymbolFlagReadOnly != 0 {
		return nil, errReadOnly
	}
	b, parts, err := c.octets(ctx, h.sym, v)
	if err != nil {
		return nil, err
	}
	if parts == nil {
		return []send{{of, name, b}}, nil
	}
	if depth == maxParts {
		return nil, fmt.Errorf("%s has too many structures in each other", name)
	}
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = p.Name
	}
	if err := c.open(ctx, names); err != nil {
		return nil, err
	}
	var out []send
	for _, p := range parts {
		s, err := c.sendsOf(ctx, of, p.Name, p.Value, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
	}
	return out, nil
}

// sendAll writes the variables, many to a request. A variable the PLC refused since its program was changed is not
// written again: its value was laid out for the program before.
func (c *conn) sendAll(ctx context.Context, all []send, errs []error) error {
	for len(all) > 0 {
		var part []client.HandleWrite
		size, n := 0, 0
		for ; n < len(all) && n < maxNames; n++ {
			if n > 0 && size+len(all[n].data) > maxBytes {
				break
			}
			h := c.get(all[n].name)
			if h == nil || h.h == nil {
				// Another reader noticed a change of the program meanwhile.
				for _, s := range all {
					errs[s.of] = errChanged
				}
				return nil
			}
			size += len(all[n].data)
			part = append(part, client.HandleWrite{Handle: h.h, Data: all[n].data})
		}
		res, err := c.dev.SumWriteHandles(ctx, part)
		var each *client.ItemsError
		if errors.Is(err, client.ErrHandleClosed) && errors.Is(err, client.ErrNotSent) {
			for _, s := range all {
				errs[s.of] = errChanged
			}
			return nil
		}
		if err != nil && !errors.As(err, &each) {
			return c.sums(err)
		}
		var gone []string
		for i, s := range all[:n] {
			var err error
			switch {
			case each != nil:
				err = each.Errors[i]
			default:
				err = res[i].Err()
			}
			if err != nil && errs[s.of] == nil {
				errs[s.of] = err
			}
			var code adscodec.ReturnCode
			if errors.As(err, &code) && stale(code) {
				gone = append(gone, s.name)
			}
		}
		if len(gone) > 0 {
			c.drop(gone, false)
		}
		all = all[n:]
	}
	return nil
}

func (c *conn) writeDirect(ctx context.Context, p point, v any) error {
	var b []byte
	switch {
	case p.wire == pb.WireType_BYTES:
		raw, ok := v.([]byte)
		if !ok || len(raw) != p.count {
			return fmt.Errorf("write %d octets", p.count)
		}
		b = raw
	case p.count > 1:
		list, ok := v.([]any)
		if !ok || len(list) != p.count {
			return fmt.Errorf("write a list of %d values", p.count)
		}
		for _, e := range list {
			one, err := encode(p.iec, e)
			if err != nil {
				return err
			}
			b = append(b, one...)
		}
	default:
		var err error
		if b, err = encode(p.iec, v); err != nil {
			return err
		}
	}
	return c.dev.Write(ctx, p.group, p.offset, b)
}

// worded is a refusal of the PLC in words.
func worded(err error, name string) string {
	var code adscodec.ReturnCode
	switch {
	case errors.Is(err, errChanged):
		code = adscodec.CodeSymbolVersionInvalid
	case !errors.As(err, &code):
		return err.Error()
	}
	switch code {
	case adscodec.CodeSymbolNotFound, adscodec.CodeInvalidArrayIndex:
		return fmt.Sprintf("the PLC has no variable %s", name)
	case adscodec.CodeInvalidAccess, adscodec.CodeAccessDenied:
		return errReadOnly.Error()
	case adscodec.CodeSymbolVersionInvalid, adscodec.CodeSymbolNotActive:
		return errChanged.Error() + " just now: write again"
	}
	return "the PLC refused: " + code.Error()
}
