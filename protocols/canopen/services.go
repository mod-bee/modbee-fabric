// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package canopen

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"time"

	canbus "github.com/otfabric/go-canbus"
	canopen "github.com/otfabric/go-canopen"
	"github.com/otfabric/go-canopen/emcy"
	"github.com/otfabric/go-canopen/master"
	"github.com/otfabric/go-canopen/nmt"
	syncobj "github.com/otfabric/go-canopen/sync"
	"github.com/otfabric/go-canopen/timestamp"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// onEvent takes what the master observed: an emergency is the value of its node's EMCY points, a heartbeat lost
// makes its node's HEARTBEAT points bad, a boot-up forgets the node's PDO configurations (a reset restores them), a
// boot procedure's end is the node's NODE value.
func (c *conn) onEvent(e master.Event) {
	n := int(e.Node)
	switch e.Kind {
	case master.EventEMCY:
		if e.EMCY != nil {
			h := heard{value: *e.EMCY, node: uint8(n), at: e.EMCY.Time}
			c.onHeard("EMCY", h)
			if n > 0 {
				c.onHeard("EMCY:"+strconv.Itoa(n), h)
			}
		}
	case master.EventHeartbeatLost:
		c.mu.Lock()
		followed := c.followed["HEARTBEAT:"+strconv.Itoa(n)]
		c.mu.Unlock()
		if followed {
			c.onHeard("HEARTBEAT:"+strconv.Itoa(n), heard{node: uint8(n), lost: true, at: e.Time})
		}
	case master.EventBootUp:
		c.mu.Lock()
		close(c.bootUp) // the PDOs not yet followed are tried again
		c.bootUp = make(chan struct{})
		var stale []pdoKey
		for k := range c.pdos {
			if k.node == n {
				delete(c.pdos, k)
				delete(c.rpdo, k)
				stale = append(stale, k)
			}
		}
		c.mu.Unlock()
		if len(stale) > 0 {
			go c.reread(stale)
		}
	case master.EventBootDone, master.EventBootFailed:
		result := "done"
		if e.Err != nil {
			result = e.Err.Error()
		}
		c.mu.Lock()
		c.booted[n] = result
		c.mu.Unlock()
	}
}

// reread reads again the PDO configurations a node's reset restored, and follows each PDO point on its COB-ID.
func (c *conn) reread(keys []pdoKey) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*c.timeout)
	defer cancel()
	for _, k := range keys {
		cfg, err := c.pdoConfig(ctx, k)
		if err != nil {
			continue
		}
		c.mu.Lock()
		for key, ps := range c.byFrame {
			var kept []point
			for _, p := range ps {
				if (p.kind == kindPDOObject || p.kind == kindPDO && p.pdo > 4) && p.pdoKey() == k && key != frameKey(cfg.COBID) {
					c.byFrame[frameKey(cfg.COBID)] = append(c.byFrame[frameKey(cfg.COBID)], p)
					continue
				}
				kept = append(kept, p)
			}
			c.byFrame[key] = kept
		}
		c.mu.Unlock()
	}
}

// onSync is a SYNC on the bus: the SYNC point's value.
func (c *conn) onSync(e syncobj.Event) { c.onHeard("SYNC", heard{value: e, at: e.Time}) }

// onTime is a TIME on the bus: the TIME point's value.
func (c *conn) onTime(e timestamp.Event) { c.onHeard("TIME", heard{value: e, at: e.Received}) }

// onGuard is node guarding's news of a guarded node: its state, or that it stopped answering.
func (c *conn) onGuard(e nmt.GuardEvent) {
	if e.Kind == nmt.GuardToggleError || e.Kind == nmt.GuardBootUp {
		return
	}
	c.onHeard("GUARD:"+strconv.Itoa(int(e.Node)), heard{value: e.State, node: uint8(e.Node), lost: e.Kind == nmt.GuardTimeout, at: e.Time})
}

// startGuarding guards a node (once): asked for its state every guard time, lost after guard time × life time factor.
func (c *conn) startGuarding(node int) {
	c.mu.Lock()
	first := !c.guarded[node]
	c.guarded[node] = true
	c.mu.Unlock()
	if !first {
		return
	}
	guard := defaultGuardTime
	if c.cfg.GuardTimeMs > 0 {
		guard = time.Duration(c.cfg.GuardTimeMs) * time.Millisecond
	}
	factor := uint8(defaultLifeTimeFactor)
	if c.cfg.LifeTimeFactor > 0 {
		factor = uint8(c.cfg.LifeTimeFactor)
	}
	_ = c.guard.Guard(canopen.NodeID(node), guard, factor)
}

// emcyValue is an emergency as the wire type: {node, code, register, data, text}, its text, or its error code.
func emcyValue(p point, h heard) any {
	e := h.value.(emcy.Event)
	text := emcy.CodeText(e.Code)
	object := map[string]any{"node": int(e.Node), "code": e.Code, "register": uint8(e.Register), "data": hex.EncodeToString(e.MSEF[:]), "text": text}
	if e.FD != nil {
		object["fd"] = e.FD
	}
	return codeValue(p.wire, uint64(e.Code), text, object)
}

// syncValue is a SYNC as the wire type: its counter (0 when it carries none), or {counter}.
func syncValue(p point, h heard) any {
	e := h.value.(syncobj.Event)
	if p.wire == pb.WireType_JSON {
		return map[string]any{"counter": e.Counter}
	}
	return scalarOrZero(p.wire, uint64(e.Counter))
}

func scalarOrZero(w pb.WireType, n uint64) any {
	v, err := scalarValue(w, n)
	if err != nil {
		return n
	}
	return v
}

// timeValue is a TIME as the wire type: ms since 1970, RFC 3339, or {time, days, ms} (days since 1984 and ms after
// midnight, as CiA 301's TIME_OF_DAY carries them).
func timeValue(p point, h heard) (any, error) {
	e := h.value.(timestamp.Event)
	if p.wire == pb.WireType_JSON {
		return map[string]any{"time": e.Time.UTC().Format(time.RFC3339Nano), "days": e.Days, "ms": e.Ms}, nil
	}
	return scalarValue(p.wire, e.Time)
}

// sendSync sends one SYNC, the producer's next counter value.
func (c *conn) sendSync(ctx context.Context) error { return c.m.SYNC().Send(ctx) }

// sendTime sends a TIME: the time written, or the gateway's clock for "now".
func (c *conn) sendTime(ctx context.Context, x any) error {
	t, err := asTime(x)
	if err != nil {
		return err
	}
	return c.m.TIME().Send(ctx, t)
}

// loopBus is the bus the gateway's own services send on: what they send is also heard by the connection (sent), as
// the gateway's socket does not hear its own frames.
type loopBus struct {
	*canbus.Bus
	sent func(*canbus.Frame)
}

func (l loopBus) Send(ctx context.Context, f *canbus.Frame) error {
	if err := l.Bus.Send(ctx, f); err != nil {
		return err
	}
	l.sent(f)
	return nil
}

// sent is a frame the gateway sent: a SYNC or TIME is the SYNC or TIME point's value, any other frame its points'
// as one the bus carried.
func (c *conn) sent(f *canbus.Frame) {
	if f.IsRemote() {
		return // a guarding request, not an answer
	}
	data := slices.Clone(f.Data[:f.Len])
	switch {
	case f.ID == 0x80 && !f.IsExtended():
		e := syncobj.Event{Time: time.Now()}
		if len(data) > 0 {
			e.Counter = data[0]
		}
		c.onSync(e)
	case f.ID == 0x100 && !f.IsExtended():
		if tod, err := timestamp.ParseFrame(f); err == nil {
			c.onTime(timestamp.Event{TimeOfDay: tod, Time: tod.Time(), Received: time.Now()})
		}
	}
	key := uint32(f.ID)
	if f.IsExtended() {
		key |= 1 << 31
	}
	c.deliver(key, data, time.Now())
}

// setBoot registers the boot procedure of the nodes the EDS describes (every node when it names none): at each
// boot-up, start the node, or write the DCF's values to it first.
func (c *conn) setBoot() error {
	if c.cfg.Boot == "" || c.cfg.Boot == "none" {
		return nil
	}
	for n := 1; n <= 127; n++ {
		if c.edsNodes != nil && !c.edsNodes[n] {
			continue
		}
		cfg := &master.BootConfig{Timeout: 4 * c.timeout}
		if c.cfg.HeartbeatTimeoutMs > 0 {
			cfg.HeartbeatTimeout = time.Duration(c.cfg.HeartbeatTimeoutMs) * time.Millisecond
		}
		if c.cfg.Boot == "configure" {
			entries, err := master.DCFEntries(c.eds, canopen.NodeID(n))
			if err != nil {
				return fmt.Errorf("the DCF's values for node %d: %w", n, err)
			}
			cfg.Entries = entries
		}
		if err := c.m.SetBoot(canopen.NodeID(n), cfg); err != nil {
			return err
		}
	}
	return nil
}
