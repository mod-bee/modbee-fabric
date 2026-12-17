// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuadrv

import (
	"sync"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// localValues are the values of points the server does not hold as a variable: an events point's last event, a
// method point's last outputs. A read returns the last one; a subscribed method point is told each new one.
type localValues struct {
	mu   sync.Mutex
	vals map[string]*pb.Value
	subs map[string]map[uint32]func([]*pb.Value)
}

func newLocalValues() *localValues {
	return &localValues{vals: map[string]*pb.Value{}, subs: map[string]map[uint32]func([]*pb.Value){}}
}

// localKey: points with the same node and options share their value.
func localKey(it *pb.Item) string { return it.GetAddress() + "\x00" + it.GetOptionsJson() }

func withID(v *pb.Value, itemID uint32) *pb.Value {
	return &pb.Value{ItemId: itemID, V: v.GetV(), Quality: v.GetQuality(), SourceTsMs: v.GetSourceTsMs()}
}

// last is the point's last value, or bad when it has none yet (no event seen, the method not called).
func (l *localValues) last(key string, itemID uint32) *pb.Value {
	l.mu.Lock()
	defer l.mu.Unlock()
	if v := l.vals[key]; v != nil {
		return withID(v, itemID)
	}
	return drv.Bad(itemID, drv.QualityBad, time.Now().UnixMilli())
}

// keep remembers a value without telling anyone (an event, already reported through its monitored item).
func (l *localValues) keep(key string, v *pb.Value) {
	l.mu.Lock()
	l.vals[key] = v
	l.mu.Unlock()
}

// set remembers a value and reports it to the points subscribed to it.
func (l *localValues) set(key string, v *pb.Value) {
	l.mu.Lock()
	l.vals[key] = v
	var reports []func()
	for id, r := range l.subs[key] {
		reports = append(reports, func() { r([]*pb.Value{withID(v, id)}) })
	}
	l.mu.Unlock()
	for _, r := range reports {
		r()
	}
}

func (l *localValues) listen(key string, itemID uint32, report func([]*pb.Value)) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.subs[key] == nil {
		l.subs[key] = map[uint32]func([]*pb.Value){}
	}
	l.subs[key][itemID] = report
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.subs[key], itemID)
	}
}
