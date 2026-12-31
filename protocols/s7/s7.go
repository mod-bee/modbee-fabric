// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package s7 is the gateway's Siemens S7 protocol (S7comm over ISO-on-TCP): absolute addresses per area (data blocks,
// merkers, inputs, outputs, peripheral I/O, timers, counters, a LOGO!'s VM), S7's own types (STRING, WSTRING,
// S5TIME, TIME, DATE, DTL …), the CPU's own points (its state, protection, identity, diagnostic buffer and blocks), a
// planner that reads neighbouring bytes as one block and packs the blocks into as few requests as the PDU holds, and
// otfabric's go-s7comm on the wire.
package s7

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-s7comm/client"
	"github.com/otfabric/go-s7comm/model"
	"github.com/otfabric/go-s7comm/wire"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	// pointBytes: the most one point takes; a point larger than a PDU is read in pieces.
	pointBytes = 16384
	mergeGap   = 16
	// smallestBlock: one block's data before the PDU is known, as a 240-byte PDU (the smallest an S7-300 negotiates)
	// answers it.
	smallestBlock = 222
)

// validate checks a point: its address, how it is read and its size in bytes.
func validate(it *pb.Item) (Address, format, error) {
	a, err := ParseAddress(it.GetAddress())
	if err != nil {
		return a, format{}, err
	}
	if a.System != "" {
		return a, format{}, validateSystem(it, a)
	}
	f, err := formatOf(it, a)
	if err != nil {
		return a, f, err
	}
	if total := f.width * drv.Count(it); total > pointBytes {
		return a, f, fmt.Errorf("%d bytes in one point; at most %d", total, pointBytes)
	}
	return a, f, nil
}

type placed struct {
	item   *pb.Item
	addr   Address
	f      format
	offset int // from the block's first unit
	span   int // units (bytes, or timers and counters)
}

type block struct {
	area  string
	unit  int // bytes per addressed unit: 1, or 2 for timers and counters
	first int
	n     int
	items []placed
}

// plan groups the points into blocks per area, each at most maxBlock bytes unless one point is larger; the CPU's
// own points come back apart.
func plan(items []*pb.Item, maxBlock int) ([]*block, []placed, map[uint32]error) {
	bad := map[uint32]error{}
	byArea := map[string][]placed{}
	var system []placed
	for _, it := range items {
		a, f, err := validate(it)
		if err != nil {
			bad[it.GetItemId()] = err
			continue
		}
		if a.System != "" {
			system = append(system, placed{item: it, addr: a})
			continue
		}
		span := f.width * drv.Count(it)
		if a.elements() {
			span = drv.Count(it)
		}
		byArea[a.Area] = append(byArea[a.Area], placed{item: it, addr: a, f: f, span: span})
	}
	areas := make([]string, 0, len(byArea))
	for k := range byArea {
		areas = append(areas, k)
	}
	sort.Strings(areas)
	var blocks []*block
	for _, name := range areas {
		es := byArea[name]
		sort.SliceStable(es, func(i, j int) bool { return es[i].addr.Offset < es[j].addr.Offset })
		unit := 1
		if es[0].addr.elements() {
			unit = 2
		}
		limit := max(maxBlock/unit, 1)
		var cur *block
		for _, e := range es {
			end := e.addr.Offset + e.span
			if cur != nil {
				curEnd := cur.first + cur.n
				if e.addr.Offset-curEnd <= mergeGap/unit && max(curEnd, end)-cur.first <= limit {
					cur.n = max(curEnd, end) - cur.first
					e.offset = e.addr.Offset - cur.first
					cur.items = append(cur.items, e)
					continue
				}
			}
			cur = &block{area: name, unit: unit, first: e.addr.Offset, n: e.span, items: []placed{e}}
			blocks = append(blocks, cur)
		}
	}
	return blocks, system, bad
}

// decode reads a point from its bytes.
func decode(p placed, b []byte) (any, error) {
	it := p.item
	count := drv.Count(it)
	bit := p.addr.Bit
	if bit < 0 {
		bit = int(it.GetBitIndex())
	}
	elems := make([]any, 0, count)
	for e := 0; e < count; e++ {
		v, err := decodeElem(p.f, it.GetWireType(), b[e*p.f.width:(e+1)*p.f.width], bit)
		if err != nil {
			return nil, err
		}
		elems = append(elems, v)
	}
	if count == 1 {
		return elems[0], nil
	}
	return elems, nil
}

// ── the protocol ─────────────────────────────────────────────────────────────────────────────────────────────────

type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	Rack *int   `json:"rack"`
	Slot *int   `json:"slot"`
	// ConnectionType: the CPU resource the gateway takes, "PG", "OP" or "S7" (S7 basic, the default).
	ConnectionType string `json:"connectionType"`
	// LocalTSAP and RemoteTSAP (hex, "0100" / "0200"): set both to reach a LOGO! or a CP by its TSAPs, past rack/slot.
	LocalTSAP    string `json:"localTsap"`
	RemoteTSAP   string `json:"remoteTsap"`
	AutoRackSlot bool   `json:"autoRackSlot"`
	MaxPDU       int    `json:"maxPdu"`
	TimeoutMs    int    `json:"timeoutMs"`
	RequestGapMs int    `json:"requestGapMs"`
}

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "s7", Label: "Siemens S7", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, _, err := validate(it)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

// defaultTimeout: how long the PLC has to answer when the connection sets none.
const defaultTimeout = 5 * time.Second

func (c Config) rackSlot() (int, int) {
	rack, slot := 0, 1
	if c.Rack != nil {
		rack = *c.Rack
	}
	if c.Slot != nil {
		slot = *c.Slot
	}
	return rack, slot
}

func tsap(s string) (uint16, error) {
	s = strings.TrimPrefix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), ".", ""), "0x")
	v, err := strconv.ParseUint(s, 16, 16)
	if err != nil {
		return 0, fmt.Errorf("%q is not a TSAP (four hex digits: 0100, 03.02)", s)
	}
	return uint16(v), nil
}

// connectionTypes: the TSAP's connection type byte per name.
var connectionTypes = map[string]int{"": 3, "S7": 3, "PG": 1, "OP": 2}

// options are the go-s7comm options for a config: rack and slot, or the TSAPs, or the usual racks and slots in turn;
// the connection type; the PDU the gateway proposes (480 unless set).
func (c Config) options(ctx context.Context) ([]client.Option, error) {
	if strings.TrimSpace(c.Host) == "" {
		return nil, errors.New("the PLC's host is not set")
	}
	port := c.Port
	if port == 0 {
		port = 102
	}
	timeout := defaultTimeout
	if c.TimeoutMs > 0 {
		timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	rack, slot := c.rackSlot()
	opts := []client.Option{client.WithDialer(drv.LineDialer(ctx).DialContext), client.WithPort(port), client.WithRackSlot(rack, slot), client.WithTimeout(timeout), client.WithRequestTimeout(timeout)}
	ct, ok := connectionTypes[strings.ToUpper(strings.TrimSpace(c.ConnectionType))]
	if !ok {
		return nil, fmt.Errorf("%q is not a connection type (PG, OP or S7)", c.ConnectionType)
	}
	switch {
	case strings.TrimSpace(c.LocalTSAP) != "" || strings.TrimSpace(c.RemoteTSAP) != "":
		local, err := tsap(c.LocalTSAP)
		if err != nil {
			return nil, fmt.Errorf("the local TSAP: %w", err)
		}
		remote, err := tsap(c.RemoteTSAP)
		if err != nil {
			return nil, fmt.Errorf("the remote TSAP: %w", err)
		}
		opts = append(opts, client.WithTSAP(local, remote))
	case c.AutoRackSlot:
		opts = append(opts, client.WithAutoRackSlot(false))
	case ct != 3:
		remote, err := wire.BuildTSAP(ct, rack, slot)
		if err != nil {
			return nil, err
		}
		opts = append(opts, client.WithTSAP(0x0100, remote))
	}
	if c.MaxPDU > 0 {
		opts = append(opts, client.WithMaxPDU(c.MaxPDU))
	}
	if c.RequestGapMs > 0 {
		opts = append(opts, client.WithRateLimit(time.Duration(c.RequestGapMs)*time.Millisecond))
	}
	return opts, nil
}

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	opts, err := c.options(ctx)
	if err != nil {
		return nil, err
	}
	cl := client.New(strings.TrimSpace(c.Host), opts...)
	if err := cl.Connect(ctx); err != nil {
		return nil, err
	}
	return &conn{cl: cl, cfg: c}, nil
}

type conn struct {
	cl  *client.Client
	cfg Config
}

// WritesAlone: a bit addressed as one is written alone, or refused (drv.AloneWriter).
func (c *conn) WritesAlone() {}

func (c *conn) Close() error { return c.cl.Close() }

// maxBlock: the bytes one block's answer holds within the negotiated PDU.
func (c *conn) maxBlock() int {
	if n := (c.cl.PDUSize() - wire.AckDataHeaderSize - 2 - 4) &^ 1; n > 0 {
		return n
	}
	return smallestBlock
}

// refused: the PLC answered, refusing (an item return code or an error class) — the point is bad, the link is up. A
// read the PLC answered short (a data block smaller than asked) is the PLC's answer too, as is an operation the CPU
// does not offer.
func refused(err error) bool {
	var s7 *wire.S7Error
	if errors.As(err, &s7) {
		return true
	}
	var ro *client.ReadOutcomeError
	if errors.As(err, &ro) && ro.Result != nil {
		switch ro.Result.Status {
		case client.ReadStatusRejected, client.ReadStatusShortRead, client.ReadStatusEmptyRead:
			return true
		}
	}
	var ve *client.ValidationError
	return errors.As(err, &ve)
}

// linkDown: the failed call ended the session (a transport failure, a request that timed out) or found none — the
// host reconnects. Any other failure is the CPU's answer (a refusal, an answer the library cannot read): only that
// point is bad and the link stays up.
func (c *conn) linkDown(err error) bool {
	return errors.Is(err, client.ErrNotConnected) || errors.Is(err, client.ErrClosed) || c.cl.PDUSize() == 0
}

// Identity: the CPU's name and order number when it gives them, its operating state, and where it answered. A CPU
// that refuses the identification still answers a read of merker byte 0 (a refusal is an answer: the CPU is there).
func (c *conn) Identity(ctx context.Context) (string, error) {
	info := c.cl.ConnectionInfo()
	name := "S7 CPU"
	if id, err := c.cl.Identify(ctx); err == nil && id != nil {
		if t := strings.TrimSpace(id.ModuleType); t != "" {
			name = t
		}
		if o := strings.TrimSpace(id.OrderNumber); o != "" {
			name += " (" + o + ")"
		}
	} else if res, rerr := c.cl.ReadArea(ctx, area("M", 0, 1)); rerr != nil {
		return "", rerr
	} else if e := res.Err(); e != nil && !refused(e) {
		return "", e
	}
	if st, err := c.cl.GetCPUState(ctx); err == nil && st != model.CPUStateUnknown {
		return drv.Identified(ctx, drv.Say("{cpu} at rack {rack}, slot {slot} answered, {state} (PDU {pdu} bytes)", "cpu", name, "rack", info.Rack,
			"slot", info.Slot, "state", st.String(), "pdu", info.PDUSize)), nil
	}
	return drv.Identified(ctx, drv.Say("{cpu} at rack {rack}, slot {slot} answered (PDU {pdu} bytes)", "cpu", name, "rack", info.Rack, "slot", info.Slot, "pdu", info.PDUSize)), nil
}

// Read reads the points once, through a plan made for them.
func (c *conn) Read(ctx context.Context, items []*pb.Item) ([]*pb.Value, error) {
	return c.Plan(items).Read(ctx)
}

// readPlan: a scan's points parsed and grouped into blocks once, for the connection's PDU size.
type readPlan struct {
	c      *conn
	items  []*pb.Item
	blocks []*block
	addrs  []model.Address
	system []placed
	// at: an item id's index in items.
	at map[uint32]int
}

func (c *conn) Plan(items []*pb.Item) drv.ReadPlan {
	blocks, system, _ := plan(items, c.maxBlock())
	p := &readPlan{c: c, items: items, blocks: blocks, system: system, addrs: make([]model.Address, len(blocks)), at: make(map[uint32]int, len(items))}
	for i, b := range blocks {
		p.addrs[i] = area(b.area, b.first, b.n)
	}
	for i, it := range items {
		p.at[it.GetItemId()] = i
	}
	return p
}

// Read reads the blocks in one request and the CPU's own points apart. A point the plan could not place is bad.
func (p *readPlan) Read(ctx context.Context) ([]*pb.Value, error) {
	out := make([]*pb.Value, len(p.items))
	set := func(it *pb.Item, v *pb.Value) { out[p.at[it.GetItemId()]] = v }
	if len(p.blocks) > 0 {
		res, err := p.c.cl.ReadMulti(ctx, p.addrs)
		if err != nil {
			return nil, err
		}
		ts := time.Now().UnixMilli()
		for i, b := range p.blocks {
			if err := res[i].Err(); err != nil {
				if !refused(err) && p.c.linkDown(err) {
					return nil, err
				}
				for _, pt := range b.items {
					set(pt.item, drv.Bad(pt.item.GetItemId(), drv.QualityBad, ts))
				}
				continue
			}
			raw := res[i].Data
			for _, pt := range b.items {
				id := pt.item.GetItemId()
				from, n := pt.offset*b.unit, pt.f.width*drv.Count(pt.item)
				if from+n > len(raw) {
					set(pt.item, drv.Bad(id, drv.QualityBad, ts))
					continue
				}
				if val, err := decode(pt, raw[from:from+n]); err == nil {
					set(pt.item, drv.ToValue(id, val, ts))
				} else {
					set(pt.item, drv.Bad(id, drv.QualityBad, ts))
				}
			}
		}
	}
	for _, pt := range p.system {
		id := pt.item.GetItemId()
		val, err := p.c.readSystem(ctx, pt.addr, pt.item)
		ts := time.Now().UnixMilli()
		switch {
		case err == nil:
			set(pt.item, drv.ToValue(id, val, ts))
		case refused(err) || !p.c.linkDown(err):
			set(pt.item, drv.Bad(id, drv.QualityBad, ts))
		default:
			return nil, err
		}
	}
	now := time.Now().UnixMilli()
	for i, it := range p.items {
		if out[i] == nil {
			out[i] = drv.Bad(it.GetItemId(), drv.QualityBad, now)
		}
	}
	return out, nil
}

var errRefused = errors.New("not written")

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	var stopped error // called off before it left
	went := false     // an item was sent
	set := func(i int, err error) {
		out[i] = &pb.WriteStatus{ItemId: items[i].GetItem().GetItemId(), Ok: err == nil}
		if err != nil {
			out[i].Error = err.Error()
		}
	}
	var multi []client.WriteItem
	var at []int
	for i, w := range items {
		addr, data, bit, err := prepareWrite(w)
		switch {
		case err != nil:
			set(i, err)
		case bit != nil:
			err := c.cl.WriteBit(ctx, model.BitAddress{Area: addr.Area, DBNumber: addr.DBNumber, ByteOffset: addr.Start, BitOffset: bit.n}, bit.on)
			if err != nil && !refused(err) && !waited(err) && c.linkDown(err) {
				return nil, err
			}
			if waited(err) {
				stopped = err
			} else {
				went = true
			}
			set(i, err)
		default:
			multi = append(multi, client.WriteItem{Addr: addr, Data: data})
			at = append(at, i)
		}
	}
	if len(multi) == 0 {
		if stopped != nil && !went {
			return nil, drv.NeverSent(stopped)
		}
		return out, nil
	}
	errs, err := c.cl.WriteMulti(ctx, multi)
	if err != nil && !refused(err) && c.linkDown(err) {
		return nil, err
	}
	for k, i := range at {
		one := err
		if k < len(errs) {
			one = errs[k]
		}
		if waited(one) {
			stopped = one
		} else {
			went = true
		}
		set(i, one)
	}
	if stopped != nil && !went {
		return nil, drv.NeverSent(stopped)
	}
	return out, nil
}

// waited: the write was called off while it waited for the controller, and nothing of it left.
func waited(err error) bool {
	return errors.Is(err, context.Canceled) && !errors.Is(err, client.ErrOutcomeUnknown)
}

// WriteBit writes one bit of an integer as the bit of the byte it lies in, which the controller changes alone.
func (c *conn) WriteBit(ctx context.Context, it *pb.Item, on bool) (*pb.WriteStatus, bool, error) {
	whole := drv.BitsOf(it)
	one, err := drv.OnlyBit(it)
	if err != nil || drv.Count(it) > 1 {
		return nil, false, nil // refused as any other point
	}
	addr, data, bit, err := prepareWrite(&pb.WriteItem{Item: whole, Value: drv.ToValue(it.GetItemId(), one, 0)})
	if err != nil || bit != nil {
		return nil, false, nil
	}
	at := -1
	for i, b := range data {
		if b == 0 {
			continue
		}
		if at >= 0 || bits.OnesCount8(b) != 1 {
			return nil, false, nil // not a plain integer (a BCD counter, a time)
		}
		at = i
	}
	if at < 0 || addr.Area == model.AreaTimer || addr.Area == model.AreaCounter {
		return nil, false, nil
	}
	err = c.cl.WriteBit(ctx, model.BitAddress{Area: addr.Area, DBNumber: addr.DBNumber, ByteOffset: addr.Start + at, BitOffset: bits.TrailingZeros8(data[at])}, on)
	if err != nil && !refused(err) && c.linkDown(err) {
		return nil, true, err
	}
	if waited(err) {
		return nil, true, drv.NeverSent(err)
	}
	st := &pb.WriteStatus{ItemId: it.GetItemId(), Ok: err == nil}
	if err != nil {
		st.Error = err.Error()
	}
	return st, true, nil
}

type bitWrite struct {
	n  int
	on bool
}

// prepareWrite turns a write into the area and bytes to write, or the bit to set.
func prepareWrite(w *pb.WriteItem) (model.Address, []byte, *bitWrite, error) {
	it := w.GetItem()
	a, f, err := validate(it)
	if err != nil {
		return model.Address{}, nil, nil, fmt.Errorf("%w: %v", errRefused, err)
	}
	switch {
	case a.System != "":
		return model.Address{}, nil, nil, fmt.Errorf("%w: %s is read only", errRefused, a.System)
	case a.Area == "I" || (a.Area == "P" && !a.Output):
		return model.Address{}, nil, nil, fmt.Errorf("%w: inputs are read-only", errRefused)
	}
	v, err := drv.FromValue(w.GetValue())
	if err != nil {
		return model.Address{}, nil, nil, fmt.Errorf("%w: %v", errRefused, err)
	}
	if f.k == kBool {
		bit := a.Bit
		if bit < 0 {
			bit = int(it.GetBitIndex())
		}
		on, err := drv.Truthy(v)
		if err != nil {
			return model.Address{}, nil, nil, fmt.Errorf("%w: %v", errRefused, err)
		}
		return area(a.Area, a.Offset, 1), nil, &bitWrite{bit, on}, nil
	}
	elems := []any{v}
	if count := drv.Count(it); count > 1 {
		list, ok := v.([]any)
		if !ok || len(list) != count {
			return model.Address{}, nil, nil, fmt.Errorf("%w: the point takes a list of %d values", errRefused, count)
		}
		elems = list
	}
	var data []byte
	for _, e := range elems {
		b, err := encodeElem(f, it, e)
		if err != nil {
			return model.Address{}, nil, nil, fmt.Errorf("%w: %v", errRefused, err)
		}
		data = append(data, b...)
	}
	return area(a.Area, a.Offset, 0), data, nil, nil
}
