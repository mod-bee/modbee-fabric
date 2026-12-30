// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	// maxNames is the most variables of one request, maxBytes the most octets its answer has.
	maxNames = 500
	maxBytes = 256 << 10
	// askAgain: how long a variable the PLC did not have is left before it is asked for again. An online change that
	// brings it is noticed at once; this is for a PLC that does not tell of one.
	askAgain = 10 * time.Second
	// checkAgain: how often a PLC that does not count its changes is asked whether its types are still the same.
	checkAgain = 5 * time.Second
	// closing: the time the PLC has to take its handles back.
	closing = 2 * time.Second

	changeCount = "TwinCAT_SystemInfoVarList._AppInfo.OnlineChangeCnt"
	changeStamp = "TwinCAT_SystemInfoVarList._AppInfo.AppTimestamp"
)

// conn is one connection to a PLC runtime, over the line to its controller.
type conn struct {
	line    *line
	dev     *client.Device
	addr    ams.Addr
	t       target
	routers *routers

	// opening: one reader at a time opens variables, or drops them after a change of the program.
	opening sync.Mutex
	mu      sync.Mutex
	handles map[string]*handle
	// mark is what the PLC said of its program when the open variables were opened ("" while not known).
	mark    string
	types   *client.Types
	checked time.Time
	tree    *tree
}

// handle is a variable opened in the PLC, or why it is not.
type handle struct {
	h   *client.Handle
	sym adscodec.Symbol
	err error
	at  time.Time
}

func (c *conn) Close() error {
	c.mu.Lock()
	open := make([]*client.Handle, 0, len(c.handles))
	for _, h := range c.handles {
		if h.h != nil {
			open = append(open, h.h)
		}
	}
	c.handles = map[string]*handle{}
	c.mu.Unlock()
	c.release(open)
	return c.routers.give(c.line)
}

// release gives handles back to the PLC, which keeps them while the line is up.
func (c *conn) release(open []*client.Handle) {
	ctx, cancel := context.WithTimeout(context.Background(), closing)
	defer cancel()
	for part := range slices.Chunk(open, maxNames) {
		if c.line.cl.Err() != nil {
			return
		}
		if _, err := c.dev.SumClose(ctx, part); err != nil {
			return
		}
	}
}

// down: the failure is of the connection, not the answer of a controller that refuses this one request.
func (c *conn) down(err error) bool {
	var code adscodec.ReturnCode
	if !errors.As(err, &code) || errors.Is(err, client.ErrConnectionLost) || errors.Is(err, client.ErrClosed) {
		return true
	}
	switch code {
	case adscodec.CodeTargetPortNotFound, adscodec.CodeTargetMachineNotFound, adscodec.CodeHostUnreachable, adscodec.CodeClientTimeoutElapsed:
		return true
	}
	return false
}

// failure words an error that ends the connection.
func (c *conn) failure(err error) error {
	return explain(err, c.t, c.addr.NetID, c.line.cl.LocalAddr().NetID)
}

var errNoSums = errors.New("the controller takes no requests for many variables")

// sums: a request for many variables was refused as a whole. A controller without such requests is asked for one
// variable at a time from the next connection on.
func (c *conn) sums(err error) error {
	if errors.Is(err, adscodec.CodeServiceNotSupported) || errors.Is(err, adscodec.CodeInvalidIndexGroup) {
		c.routers.oneByOne(c.line)
		return fmt.Errorf("%w: %w", errNoSums, err)
	}
	return c.failure(err)
}

// get is an open variable, nil while it was never asked for.
func (c *conn) get(name string) *handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handles[name]
}

// open opens the variables that are not open yet; what the PLC does not have is asked for again after a while.
func (c *conn) open(ctx context.Context, names []string) error {
	if len(c.missing(names)) == 0 {
		return nil
	}
	c.opening.Lock()
	defer c.opening.Unlock()
	if c.marked() == "" {
		// What the program is comes before the variables, so that a change while they are opened is noticed.
		if err := c.openNow(ctx, c.missing([]string{changeCount, changeStamp})); err != nil {
			return err
		}
		m, err := c.readMark(ctx)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.mark = m
		c.mu.Unlock()
	}
	return c.openNow(ctx, c.missing(names))
}

func (c *conn) marked() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mark
}

func (c *conn) missing(names []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, n := range names {
		if h := c.handles[n]; h == nil || h.h == nil && time.Since(h.at) > askAgain {
			out = append(out, n)
		}
	}
	return out
}

func (c *conn) openNow(ctx context.Context, names []string) error {
	for part := range slices.Chunk(names, maxNames) {
		got, err := c.dev.SumOpen(ctx, part)
		if err != nil {
			return c.sums(err)
		}
		now := time.Now()
		c.mu.Lock()
		for i, r := range got {
			h := &handle{h: r.Handle, err: r.Err, at: now}
			if r.Handle != nil {
				h.sym = r.Handle.Symbol()
			}
			c.handles[part[i]] = h
		}
		c.mu.Unlock()
	}
	return nil
}

// drop forgets variables whose handles the PLC does not take any more, or all of them with what is known of the types.
func (c *conn) drop(names []string, all bool) {
	c.opening.Lock()
	defer c.opening.Unlock()
	c.mu.Lock()
	var open []*client.Handle
	take := func(n string) {
		if h := c.handles[n]; h != nil {
			if h.h != nil {
				open = append(open, h.h)
			}
			delete(c.handles, n)
		}
	}
	for _, n := range names {
		take(n)
	}
	if all {
		for n := range c.handles {
			take(n)
		}
		c.mark, c.types, c.tree = "", nil, nil
	}
	c.mu.Unlock()
	c.release(open)
}

// got is what the PLC answered for one open variable.
type got struct {
	sym  adscodec.Symbol
	data []byte
	err  error
}

var errChanged = errors.New("the PLC's program was changed")

// fetch reads variables by name, with what tells a change of the program beside them: after one, everything is opened
// again and read once more (another reader may have dropped them meanwhile), so that a value is never taken apart by the types of the program before.
func (c *conn) fetch(ctx context.Context, names []string) (map[string]got, error) {
	for try := 1; ; try++ {
		out, err := c.fetchOnce(ctx, names)
		if !errors.Is(err, errChanged) || try == 3 {
			return out, err
		}
	}
}

func (c *conn) fetchOnce(ctx context.Context, names []string) (map[string]got, error) {
	if err := c.open(ctx, names); err != nil {
		return nil, err
	}
	mark := c.marked()
	out := make(map[string]got, len(names)+2)
	var open []*client.Handle
	var of, gone []string
	size := 0
	flush := func() error {
		if len(open) == 0 {
			return nil
		}
		res, err := c.dev.SumReadHandles(ctx, open)
		if err != nil {
			if errors.Is(err, client.ErrHandleClosed) {
				return errChanged // another reader noticed the change and closed them
			}
			return c.sums(err)
		}
		for i, r := range res {
			g := out[of[i]]
			if g.data, g.err = r.Data, r.Err(); stale(r.Code) {
				gone = append(gone, of[i])
			}
			out[of[i]] = g
		}
		open, of, size = open[:0], of[:0], 0
		return nil
	}
	add := func(n string) error {
		h := c.get(n)
		switch {
		case h == nil:
			return errChanged
		case h.h == nil:
			out[n] = got{err: h.err}
			return nil
		}
		if len(open) == maxNames || size+int(h.sym.Size) > maxBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		out[n], open, of, size = got{sym: h.sym}, append(open, h.h), append(of, n), size+int(h.sym.Size)
		return nil
	}
	// The marks are read last: the values before them are of the program they tell.
	for _, n := range append(slices.Clone(names), changeCount, changeStamp) {
		if _, dup := out[n]; dup {
			continue
		}
		if err := add(n); err != nil {
			return nil, err
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	switch {
	case mark != "" && markOf(out) != mark:
		c.drop(nil, true)
		return out, errChanged
	case len(gone) > 0:
		c.drop(gone, false)
		return out, errChanged
	}
	return out, nil
}

// stale: the PLC does not take a handle any more, since its program was changed.
func stale(code adscodec.ReturnCode) bool {
	return code == adscodec.CodeSymbolVersionInvalid || code == adscodec.CodeSymbolNotActive || code == adscodec.CodeSymbolNotFound
}

// markOf is what the PLC says of its program: when it was compiled, and how often it was changed online since.
func markOf(of map[string]got) string {
	a, b := of[changeCount], of[changeStamp]
	if a.err != nil && b.err != nil || a.data == nil && b.data == nil {
		return "-"
	}
	return string(a.data) + "/" + string(b.data)
}

func (c *conn) readMark(ctx context.Context) (string, error) {
	out := map[string]got{}
	for _, n := range []string{changeCount, changeStamp} {
		h := c.get(n)
		if h == nil || h.h == nil {
			continue
		}
		b, err := h.h.Read(ctx)
		if err != nil && c.down(err) {
			return "", c.failure(err)
		}
		out[n] = got{data: b, err: err}
	}
	return markOf(out), nil
}

// table is the PLC's type table, by which structures are taken apart and enumerations named: read when the first value
// needs it.
func (c *conn) table(ctx context.Context) (*client.Types, error) {
	c.opening.Lock()
	defer c.opening.Unlock()
	c.mu.Lock()
	t, mark, checked := c.types, c.mark, c.checked
	c.mu.Unlock()
	if t != nil {
		if mark != "-" || time.Since(checked) < checkAgain {
			return t, nil
		}
		err := t.Check(ctx)
		if err == nil {
			c.mu.Lock()
			c.checked = time.Now()
			c.mu.Unlock()
			return t, nil
		}
		if !errors.Is(err, client.ErrStaleTypes) {
			return nil, err
		}
	}
	t, err := c.dev.Types(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.types, c.checked = t, time.Now()
	c.mu.Unlock()
	return t, nil
}

// asked is an item to read: its point, and the variables it takes.
type asked struct {
	it    *pb.Item
	p     point
	err   error
	names []string
}

// plan reads a set of items by their variables.
type plan struct {
	c      *conn
	all    []asked
	names  []string
	direct []adscodec.ReadRequest
	state  bool
}

func (c *conn) Plan(items []*pb.Item) drv.ReadPlan { return c.planOf(items) }

func (c *conn) planOf(items []*pb.Item) *plan {
	pl := &plan{c: c, all: make([]asked, len(items))}
	for i, it := range items {
		a := asked{it: it}
		if a.p, a.err = parse(it); a.err == nil {
			switch a.p.kind {
			case atState:
				pl.state = true
			case atProgram:
				a.names = []string{changeCount, changeStamp}
			case atDirect:
				pl.direct = append(pl.direct, adscodec.ReadRequest{Group: a.p.group, Offset: a.p.offset, Length: uint32(a.p.size * a.p.count)})
			case atSymbol:
				a.names = a.p.names()
			}
		}
		pl.names = append(pl.names, a.names...)
		pl.all[i] = a
	}
	slices.Sort(pl.names)
	pl.names = slices.Compact(pl.names)
	return pl
}

// names are the variables a point takes: itself, or the elements that follow the one it names.
func (p point) names() []string {
	if p.count > 1 {
		if row, err := inARow(p.name, p.count); err == nil {
			return row
		}
	}
	return []string{p.name}
}

func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.planOf(items).Read(ctx)
}

func (pl *plan) Read(ctx context.Context) ([]*pb.Value, error) {
	c := pl.c
	var vars map[string]got
	var direct []adscodec.SumResult
	var state adscodec.DeviceState
	var err error
	if len(pl.names) > 0 {
		if vars, err = c.fetch(ctx, pl.names); err != nil && !errors.Is(err, errChanged) {
			return nil, err
		}
	}
	if len(pl.direct) > 0 {
		if direct, err = c.dev.SumReadAll(ctx, pl.direct); err != nil {
			return nil, c.sums(err)
		}
	}
	if pl.state {
		if state, err = c.dev.State(ctx); err != nil {
			return nil, c.failure(err)
		}
	}
	now := time.Now().UnixMilli()
	out := make([]*pb.Value, len(pl.all))
	at := 0
	for i, a := range pl.all {
		var v any
		err := a.err
		if err == nil {
			switch a.p.kind {
			case atState:
				v = any(stateText(state.ADS))
				if a.p.wire == pb.WireType_BOOL {
					v = state.ADS == adscodec.StateRun
				}
			case atProgram:
				v, err = c.program(ctx, vars)
			case atDirect:
				r := direct[at]
				at++
				if err = r.Err(); err == nil {
					v, err = directValue(a.p, r.Data)
				}
			case atSymbol:
				v, err = c.symbolValue(ctx, a, vars)
			}
		}
		if err != nil {
			if c.line.cl.Err() != nil {
				return nil, c.failure(c.line.cl.Err())
			}
			drv.Trace(drv.ConnectionOf(ctx), "", nil, a.it.GetAddress()+": "+err.Error())
			out[i] = drv.Bad(a.it.GetItemId(), drv.QualityBad, now)
			continue
		}
		out[i] = drv.ToValue(a.it.GetItemId(), v, now)
	}
	return out, nil
}

// symbolValue is a point's value from its variables: the one it names, or the elements in a row as one list.
func (c *conn) symbolValue(ctx context.Context, a asked, vars map[string]got) (any, error) {
	if len(a.names) == 1 {
		g := vars[a.names[0]]
		if g.err != nil {
			return nil, g.err
		}
		return c.value(ctx, a.p, g.sym, g.data)
	}
	list := make([]any, len(a.names))
	one := a.p
	one.count = 1
	for i, n := range a.names {
		g := vars[n]
		if g.err != nil {
			return nil, g.err
		}
		v, err := c.value(ctx, one, g.sym, g.data)
		if err != nil {
			return nil, err
		}
		list[i] = v
	}
	return list, nil
}

// program is the @program point: a short text that stays as it is while the PLC's program does.
func (c *conn) program(ctx context.Context, vars map[string]got) (any, error) {
	if m := markOf(vars); m != "-" {
		return drv.Fingerprint([]byte(m)), nil
	}
	// A PLC without them (TwinCAT 2) has one number that another download changes.
	b, err := c.dev.Read(ctx, adscodec.GroupSymbolVersion, 0, 1)
	if err != nil {
		return nil, err
	}
	return drv.Fingerprint(b), nil
}

// stateText is what a PLC does, in a word (Run, Stop, Config).
func stateText(s adscodec.State) string { return s.String() }

// directValue is the value at an index group and offset, read as the point's own type.
func directValue(p point, b []byte) (any, error) {
	if len(b) < p.size*p.count {
		return nil, errors.New("the PLC sent fewer octets than the value has")
	}
	if p.wire == pb.WireType_BYTES {
		return slices.Clone(b), nil
	}
	list := make([]any, p.count)
	for i := range list {
		v, err := adscodec.DecodeValue(p.iec, b[i*p.size:(i+1)*p.size])
		if err != nil {
			return nil, err
		}
		if list[i], err = asWire(v, p.iec, p.wire); err != nil {
			return nil, err
		}
	}
	if p.count == 1 {
		return list[0], nil
	}
	return list, nil
}
