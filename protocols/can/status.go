// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// status is the bus's value a bus:<name> point reads: the controller's state and error counters (from the operating
// system for a SocketCAN controller, from an slcan adapter's state records, else from the error frames received),
// and the frames and error frames counted since the connection opened.
func (c *conn) status(name string) any {
	stats := c.bus.Stats()
	switch name {
	case "txFrames":
		return stats.TxFrames
	case "rxFrames":
		return stats.RxFrames
	case "errorFrames":
		return stats.RxErrors
	case "dropped":
		return stats.Dropped
	}
	state := c.bus.State().String()
	c.mu.Lock()
	tx, rx := c.txErrors, c.rxErrors
	c.mu.Unlock()
	switch {
	case c.adapter != nil:
		st, t, r := c.adapter.State()
		state, tx, rx = st.String(), t, r
	case c.cfg.Transport == "socketcan":
		if st, t, r, ok := canlink.Controller(c.cfg.Interface); ok {
			state, tx, rx = st, t, r
		}
	}
	switch name {
	case "txErrors":
		return uint64(tx)
	case "rxErrors":
		return uint64(rx)
	}
	return state
}

func (c *conn) busValue(it *pb.Item, p point) *pb.Value {
	return drv.ToValue(it.GetItemId(), c.status(p.status), time.Now().UnixMilli())
}

// busReports reports a subscription's bus values at its period, when they change.
func (c *conn) busReports(items []*pb.Item, ps []point, which []int, periodMs uint32, stop chan struct{}, send func([]*pb.Value)) {
	t := time.NewTicker(period(periodMs))
	defer t.Stop()
	last := map[int]*pb.Value{}
	for {
		var vals []*pb.Value
		for _, i := range which {
			v := c.busValue(items[i], ps[i])
			if !drv.SameValue(last[i], v) {
				last[i] = v
				vals = append(vals, v)
			}
		}
		if len(vals) > 0 {
			send(vals)
		}
		select {
		case <-stop:
			return
		case <-c.run.Done():
			return
		case <-t.C:
		}
	}
}
