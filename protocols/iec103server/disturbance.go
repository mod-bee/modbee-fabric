// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103server

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/iec103"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// full is the largest disturbance value: a channel's full scale.
const full = 32767

// sample is the channels' values and the indications' states at one instant.
type sample struct {
	at       time.Time
	channels []int16
	states   []iec103.DPI
}

// recorder is the gateway's disturbance recorder: every interval it samples the channel rows and the indications (the
// last value core gave each); when the trigger tag turns on, the samples before it and the ones after it become a
// record, listed (at most eight, the oldest dropped) and transferred by the library on the controlling system's
// order. A record is deleted when its transfer was acknowledged positively.
type recorder struct {
	s *Server

	mu       sync.Mutex
	cfg      Disturbances
	fun      iec103.FunctionType
	channels []Point
	tags     []Point
	ring     []sample
	cur      *pending
	last     bool // the trigger's state
	records  []*iec103.Disturbance
	faults   []iec103.RecordedFault
	fan      uint16
}

type pending struct {
	samples []sample
	left    int
	trigger time.Time
}

func newRecorder(s *Server) *recorder { return &recorder{s: s} }

func (r *recorder) configure(c Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cfg != c.Disturbances {
		r.ring, r.cur = nil, nil
	}
	r.cfg, r.fun = c.Disturbances, iec103.FunctionType(c.FunctionType)
	r.channels, r.tags = nil, nil
	for _, p := range c.Points {
		switch p.Kind {
		case KindChannel:
			r.channels = append(r.channels, p)
		case KindIndication:
			r.tags = append(r.tags, p)
		}
	}
}

func (r *recorder) enabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg.Enabled
}

// values watches the trigger: its turning on starts a record.
func (r *recorder) values(vals []northbound.Value) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cfg.Enabled {
		return
	}
	for _, v := range vals {
		if v.ID != r.cfg.Trigger {
			continue
		}
		n, ok := number(v.V)
		on := ok && n != 0
		if on && !r.last && r.cur == nil {
			before := append([]sample(nil), r.ring...)
			r.cur = &pending{samples: before, left: r.cfg.After, trigger: time.Now()}
			r.s.logf("disturbance recording started by %s", r.cfg.Trigger)
		}
		r.last = on
	}
}

// run samples every interval until ctx ends.
func (r *recorder) run(ctx context.Context) {
	for {
		r.mu.Lock()
		every := time.Duration(r.cfg.IntervalMs) * time.Millisecond
		on := r.cfg.Enabled
		r.mu.Unlock()
		if !on || every <= 0 {
			every = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if on {
			r.sample()
		}
	}
}

func (r *recorder) sample() {
	r.s.mu.Lock()
	sm := sample{at: time.Now()}
	r.mu.Lock()
	for _, p := range r.channels {
		n, ok := number(r.s.values[p.TagID].v)
		raw := int16(0)
		if ok {
			x := math.Round(n / p.scale() * full)
			raw = int16(math.Max(-full, math.Min(full, x)))
		}
		sm.channels = append(sm.channels, raw)
	}
	for _, p := range r.tags {
		sm.states = append(sm.states, dpi(p, r.s.values[p.TagID]))
	}
	r.s.mu.Unlock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.samples = append(r.cur.samples, sm)
		if r.cur.left--; r.cur.left <= 0 {
			r.finish()
		}
	}
	r.ring = append(r.ring, sm)
	if over := len(r.ring) - r.cfg.Before; over > 0 {
		r.ring = r.ring[over:]
	}
}

// finish makes the pending samples a record and announces it.
func (r *recorder) finish() {
	ss := r.cur.samples
	r.cur = nil
	if len(ss) == 0 {
		return
	}
	r.fan++
	d := &iec103.Disturbance{Fun: r.fun, TOV: iec103.TOVInstantaneous, FAN: r.fan, NOF: r.fan,
		Interval: uint16(r.cfg.IntervalMs * 1000), Start: cp.Timestamp{Time: ss[0].at}}
	for i, p := range r.channels {
		ch := iec103.Channel{ACC: uint8(p.Channel), RPV: float32(p.scale()), RSV: float32(p.scale()), RFA: float32(full / p.scale())}
		for _, sm := range ss {
			ch.Values = append(ch.Values, sm.channels[i])
		}
		d.Channels = append(d.Channels, ch)
	}
	for i, p := range r.tags {
		var prev iec103.DPI
		for pos, sm := range ss {
			if st := sm.states[i]; st != 0 && (pos == 0 || st != prev) {
				d.Tags = append(d.Tags, iec103.TagChange{Pos: uint16(pos), Tag: iec103.Tag{Fun: iec103.FunctionType(p.Fun), Inf: iec103.InfoNumber(p.Inf), DPI: st}})
				prev = st
			}
		}
	}
	sortChannels(d.Channels)
	r.records = append(r.records, d)
	r.faults = append(r.faults, iec103.RecordedFault{FAN: d.FAN, SOF: iec103.SOFOTEV, Time: cp.Timestamp{Time: ss[0].at}})
	if len(r.records) > iec103.MaxDisturbances {
		r.records, r.faults = r.records[1:], r.faults[1:]
	}
	r.s.logf("disturbance %d recorded: %d values of %d channels", d.FAN, len(ss), len(d.Channels))
	go func() {
		r.s.mu.Lock()
		lib := r.s.lib
		r.s.mu.Unlock()
		if lib != nil {
			_ = lib.SendDisturbanceList()
		}
	}()
}

func sortChannels(cs []iec103.Channel) {
	for i := 1; i < len(cs); i++ {
		for j := i; j > 0 && cs[j].ACC < cs[j-1].ACC; j-- {
			cs[j], cs[j-1] = cs[j-1], cs[j]
		}
	}
}

// List is the recorded disturbances (the library's DisturbanceSource).
func (r *recorder) List() []iec103.RecordedFault {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]iec103.RecordedFault(nil), r.faults...)
}

// Record is the record of fault number fan.
func (r *recorder) Record(fan uint16) (*iec103.Disturbance, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.records {
		if d.FAN == fan {
			return d, true
		}
	}
	return nil, false
}

// Transmitted deletes a record whose transfer was acknowledged positively.
func (r *recorder) Transmitted(fan uint16, ok bool) {
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, d := range r.records {
		if d.FAN == fan {
			r.records = append(r.records[:i], r.records[i+1:]...)
			r.faults = append(r.faults[:i], r.faults[i+1:]...)
			return
		}
	}
}
