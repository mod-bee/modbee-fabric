// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// longRequest bounds a request a large station answers at length (an interrogation, a file).
const longRequest = 60 * time.Second

// run is what the connection does on its own: on connecting a general interrogation of every station, then its clock
// as the settings ask and its counters (read as they stand, unless the settings read them periodically their own way);
// then each of these again as often as they ask. What it does on connecting counts as one interrogation under way
// (Start began it): a read, a write's command or a browse waits for all of it.
func (c *Conn) run() {
	c.interrogate(c.broadcast())
	if c.cfg.ClockSync == "connect" || c.cfg.ClockSync == "periodic" {
		c.syncClocks()
	}
	if c.cfg.CounterS > 0 {
		c.counters()
	} else {
		c.readCounters()
	}
	c.end()
	var tickers []*time.Ticker
	defer func() {
		for _, t := range tickers {
			t.Stop()
		}
	}()
	tick := func(s int) <-chan time.Time {
		if s <= 0 {
			return nil
		}
		t := time.NewTicker(seconds(s))
		tickers = append(tickers, t)
		return t.C
	}
	gi, ci, cs := tick(c.cfg.InterrogateS), tick(c.cfg.CounterS), tick(0)
	if c.cfg.ClockSync == "periodic" {
		cs = tick(c.cfg.ClockSyncS)
	}
	for {
		select {
		case <-c.done:
			return
		case <-gi:
			c.interrogate(c.broadcast())
		case <-ci:
			c.counters()
		case <-cs:
			c.syncClocks()
		}
	}
}

// stations are the common addresses heard from, or the broadcast address before any has been.
func (c *Conn) stations() []asdu.CommonAddr {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cas) == 0 {
		return []asdu.CommonAddr{c.broadcast()}
	}
	out := make([]asdu.CommonAddr, 0, len(c.cas))
	for ca := range c.cas {
		out = append(out, ca)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// interrogate asks a station (or every one) for all its points; the answers arrive as reports.
func (c *Conn) interrogate(ca asdu.CommonAddr) {
	c.begin()
	defer c.end()
	ctx, cancel := context.WithTimeout(context.Background(), longRequest)
	defer cancel()
	if answers, err := c.st.Interrogate(ctx, ca, asdu.QOIStation); err == nil {
		c.delivered(answers)
		c.completed(ca, fnInterrogation)
	}
}

// begin and end bracket an interrogation (its answers arrive as reports until it ends).
func (c *Conn) begin() { c.interrogating.Add(1) }

func (c *Conn) end() {
	if c.interrogating.Add(-1) == 0 {
		c.imu.Lock()
		close(c.idle)
		c.idle = make(chan struct{})
		c.imu.Unlock()
	}
}

// quiet says whether no interrogation is under way; idle is closed when the last one under way ends.
func (c *Conn) quiet() (idle <-chan struct{}, quiet bool) {
	c.imu.Lock()
	idle = c.idle
	c.imu.Unlock()
	return idle, c.interrogating.Load() <= 0
}

// settled waits while an interrogation is under way (its answers are still arriving), until the deadline.
func (c *Conn) settled(deadline time.Time) {
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	for {
		idle, quiet := c.quiet()
		if quiet {
			return
		}
		select {
		case <-idle:
		case <-t.C:
			return
		case <-c.done:
			return
		}
	}
}

// syncClocks sets every station's clock to the gateway's.
func (c *Conn) syncClocks() {
	for _, ca := range c.stations() {
		c.syncClock(ca)
	}
}

// syncClock sets a station's clock, the line's delay measured and sent first when the settings ask.
func (c *Conn) syncClock(ca asdu.CommonAddr) {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
	defer cancel()
	if c.cfg.ClockDelay && ca != c.broadcast() {
		if err := c.acquireDelay(ctx, ca); err != nil {
			return
		}
	}
	if err := c.st.ClockSync(ctx, ca, time.Now()); err == nil {
		c.completed(ca, fnClockSync)
	}
}

// acquireDelay runs the delay acquisition (IEC 60870-5-101 7.4.12): the transmission delay measured with C_CD_NA_1,
// then sent to the station, which corrects the clock synchronisations that follow by it.
func (c *Conn) acquireDelay(ctx context.Context, ca asdu.CommonAddr) error {
	d, ok := c.st.(Delayer)
	if !ok {
		return errors.New("this station has no delay acquisition")
	}
	delay, err := d.MeasureDelay(ctx, ca)
	if err != nil {
		return fmt.Errorf("measuring the delay: %w", err)
	}
	if err := d.SetDelay(ctx, ca, delay); err != nil {
		return fmt.Errorf("sending the delay: %w", err)
	}
	return nil
}

// counters runs the counter interrogation the settings ask of every station.
func (c *Conn) counters() {
	freeze, _ := c.cfg.freeze()
	request, _ := counterRequest(c.cfg.CounterGroup)
	for _, ca := range c.stations() {
		_ = c.countersOf(ca, request, freeze)
	}
}

// readCounters reads every station's totals as they stand (nothing frozen or reset), so a counter point has a value from
// the start.
func (c *Conn) readCounters() {
	for _, ca := range c.stations() {
		_ = c.countersOf(ca, asdu.CounterGeneral, asdu.FreezeRead)
	}
}

// countersOf freezes or resets a station's counters as asked, then reads them; the totals arrive as reports. It counts
// as an interrogation under way (a station refuses a second one pending).
func (c *Conn) countersOf(ca asdu.CommonAddr, request, freeze uint8) error {
	c.begin()
	defer c.end()
	ctx, cancel := context.WithTimeout(context.Background(), longRequest)
	defer cancel()
	if freeze != asdu.FreezeRead {
		// A freeze or reset is only confirmed: the frozen totals are read by the request that follows.
		if _, err := c.st.CounterInterrogate(ctx, ca, request, freeze); err != nil {
			return err
		}
	}
	if freeze == asdu.FreezeResetOnly {
		c.completed(ca, fnCounterInterrogation)
		return nil
	}
	answers, err := c.st.CounterInterrogate(ctx, ca, request, asdu.FreezeRead)
	if err != nil {
		return err
	}
	c.delivered(answers)
	c.completed(ca, fnCounterInterrogation)
	return nil
}

// restarted: a station's end of initialisation. It is interrogated again, its clock set and its counters read, as the
// settings ask.
func (c *Conn) restarted(ca asdu.CommonAddr) {
	c.interrogate(ca)
	if c.cfg.ClockSync == "connect" || c.cfg.ClockSync == "periodic" {
		c.syncClock(ca)
	}
	if c.cfg.CounterS > 0 {
		freeze, _ := c.cfg.freeze()
		request, _ := counterRequest(c.cfg.CounterGroup)
		_ = c.countersOf(ca, request, freeze)
	} else {
		_ = c.countersOf(ca, asdu.CounterGeneral, asdu.FreezeRead)
	}
}

// fileChanged: a station announced a file in its directory; one a subscription follows is downloaded again.
func (c *Conn) fileChanged(ca asdu.CommonAddr, e asdu.FileDirectoryEntry) {
	a := addr{kind: kindFile, ca: ca, ioa: e.IOA, name: e.Name}
	_, known := c.Last(a.key())
	if c.Listening() && known {
		c.fetch(a)
	}
}

// fetch downloads a file and keeps it as its address's report.
func (c *Conn) fetch(a addr) (Report, error) {
	ctx, cancel := context.WithTimeout(context.Background(), longRequest)
	defer cancel()
	files, ok := c.st.(Files)
	if !ok {
		return Report{}, errors.New("this station has no file transfer")
	}
	data, err := files.GetFile(ctx, a.ca, a.ioa, a.name)
	if err != nil {
		return Report{}, err
	}
	now := NowMs()
	r := Report{Value: data, Quality: drv.QualityGood, At: now}
	c.Keep(a.key(), r)
	return r, nil
}

// readFile is a file as the station holds it now.
func (c *Conn) readFile(ctx context.Context, it *pb.Item, a addr) *pb.Value {
	type got struct {
		r   Report
		err error
	}
	ch := make(chan got, 1)
	go func() { r, err := c.fetch(a); ch <- got{r, err} }()
	select {
	case g := <-ch:
		if g.err != nil {
			return drv.Bad(it.GetItemId(), drv.QualityBad, NowMs())
		}
		return ValueOf(it, g.r)
	case <-ctx.Done():
		return drv.Bad(it.GetItemId(), drv.QualityBad, NowMs())
	}
}
