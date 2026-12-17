// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	canbus "github.com/otfabric/go-canbus"
	"github.com/otfabric/go-canbus/candb"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// browseListen is how long a browse listens to the bus for the identifiers on it.
const browseListen = time.Second

// Browse lists the bus: the CAN database's messages with their signals, the frames heard on the bus that it does not
// define (a bytes point each), and the bus's own values under "bus".
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.gone(); err != nil {
		return err
	}
	b := &browser{c: c, send: send, limit: int(req.GetLimit())}
	from := strings.TrimSpace(req.GetFrom())
	if from == "" {
		// Hear what the bus carries first: every identifier's newest frame is kept.
		t := time.NewTimer(min(c.timeout, browseListen))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	err := b.children(from, max(int(req.GetDepth()), 1))
	if errors.Is(err, errFull) {
		return nil
	}
	return err
}

var errFull = errors.New("the browse's limit is reached")

type browser struct {
	c     *conn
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

// children sends the nodes under from ("" for the top), and theirs to depth.
func (b *browser) children(from string, depth int) error {
	c := b.c
	writable := !c.cfg.ListenOnly
	switch {
	case from == "":
		var defined []key
		if c.db != nil {
			for _, m := range c.db.Messages {
				k := messageKey(m)
				defined = append(defined, k)
				desc := fmt.Sprintf("%d bytes", m.Length)
				if m.CycleTime > 0 {
					desc += fmt.Sprintf(", every %d ms", m.CycleTime)
				}
				if m.Comment != "" {
					desc += "; " + m.Comment
				}
				if err := b.node(&pb.BrowseNode{Address: k.String(), Name: m.Name, HasChildren: len(m.Signals) > 0, Readable: true,
					Writable: writable, WireType: pb.WireType_BYTES, Description: desc}, depth); err != nil {
					return err
				}
			}
		}
		c.mu.Lock()
		var heard []key
		lengths := map[key]int{}
		for s, f := range c.last {
			if !s.isTP && !slices.Contains(defined, s.k) {
				heard = append(heard, s.k)
				lengths[s.k] = len(f.data)
			}
		}
		c.mu.Unlock()
		slices.SortFunc(heard, func(a, b key) int { return strings.Compare(a.String(), b.String()) })
		for _, k := range heard {
			if err := b.node(drv.Described(&pb.BrowseNode{Address: k.String(), Name: k.String(), Readable: true, Writable: writable,
				WireType: pb.WireType_BYTES}, drv.Say("heard on the bus, {bytes} bytes", "bytes", lengths[k])), depth); err != nil {
				return err
			}
		}
		return b.node(&pb.BrowseNode{Address: "bus", Name: "Bus", HasChildren: true, Description: "the bus's state, error counters and frame counters"}, depth)
	case from == "bus":
		for _, name := range busValues {
			w := pb.WireType_UINT64
			if name == "state" {
				w = pb.WireType_STRING
			}
			if err := b.node(&pb.BrowseNode{Address: "bus:" + name, Name: name, Parent: "bus", Readable: true, WireType: w}, depth); err != nil {
				return err
			}
		}
		return nil
	}
	p, err := parse(from)
	if err != nil || p.kind != kindFrame || !p.whole || c.db == nil {
		return fmt.Errorf("%q has nothing under it to browse", from)
	}
	m := c.db.Message(canbus.ID(p.src.k.id), p.src.k.ext)
	if m == nil {
		return fmt.Errorf("the CAN database defines no message %s", from)
	}
	for _, s := range m.Signals {
		if err := b.node(signalNode(m, s, from, writable), depth); err != nil {
			return err
		}
	}
	return nil
}

func signalNode(m *candb.Message, s *candb.Signal, parent string, writable bool) *pb.BrowseNode {
	return &pb.BrowseNode{Address: m.Name + "." + s.Name, Name: s.Name, Parent: parent, Readable: true, Writable: writable,
		WireType: signalWire(s), Description: describe(s)}
}

// Discover finds the gateway's CAN interfaces (SocketCAN, Linux): each one up or down, with the frames it carries.
func (Protocol) Discover(_ context.Context, _ *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	list, err := canlink.Interfaces()
	if errors.Is(err, canbus.ErrUnsupported) {
		return errors.New("only Linux has SocketCAN interfaces to find: name the slcan adapter's serial port instead")
	}
	if err != nil {
		return fmt.Errorf("listing the CAN interfaces: %w", err)
	}
	for _, i := range list {
		frames := "classic"
		switch {
		case i.MTU >= 76:
			frames = "xl"
		case i.FD():
			frames = "fd"
		}
		cfg, _ := json.Marshal(map[string]any{"transport": "socketcan", "interface": i.Name, "frames": frames})
		kind := map[string]string{"classic": "CAN", "fd": "CAN FD", "xl": "CAN XL"}[frames]
		var desc drv.Words
		switch {
		case i.Virtual() && i.Up:
			desc = drv.Say("Virtual {kind} interface, up", "kind", kind)
		case i.Virtual():
			desc = drv.Say("Virtual {kind} interface, down", "kind", kind)
		case i.BitTiming != nil && i.BitTiming.Bitrate > 0 && i.Up:
			desc = drv.Say("{kind} interface at {bitrate} bit/s, up", "kind", kind, "bitrate", i.BitTiming.Bitrate)
		case i.BitTiming != nil && i.BitTiming.Bitrate > 0:
			desc = drv.Say("{kind} interface at {bitrate} bit/s, down", "kind", kind, "bitrate", i.BitTiming.Bitrate)
		case i.Up:
			desc = drv.Say("{kind} interface, up", "kind", kind)
		default:
			desc = drv.Say("{kind} interface, down", "kind", kind)
		}
		if err := send(drv.Found(&pb.DiscoveredDevice{Name: i.Name, ConfigJson: string(cfg), Via: "SocketCAN"}, desc, drv.Words{})); err != nil {
			return err
		}
	}
	return nil
}
