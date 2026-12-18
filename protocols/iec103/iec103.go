// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package iec103 is the gateway's IEC 60870-5-103 driver, the control system of a protection relay on a serial line or
// serial server, on otfabric's go-iec60870-5. Indications and measurands come by general interrogation, spontaneously
// and cyclically (the gateway polls), and are kept with their time tags. `160/16` is an indication (DPI 1 OFF, 2 ON),
// written as a general command; `160/148` a set of measurands, `160/148/2` one of them, a fraction of the full scale.
// `generic/1/2` is a generic entry (read by kind of description, written with execution); `160/disturbances` lists
// the recorded disturbances and `160/disturbance/7` transfers one whole. `interrogation`, `generic-interrogation` and
// `clock-sync` run when written; `identification` is the relay's ASDU 5.
package iec103

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/client"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// firstReport: how long a read waits for a point the relay has not reported yet (an interrogation or the next cycle
// of measurands brings it).
const firstReport = 3 * time.Second

var (
	numbers = map[pb.WireType]bool{pb.WireType_BOOL: true, pb.WireType_UINT8: true, pb.WireType_INT16: true, pb.WireType_INT32: true,
		pb.WireType_UINT32: true, pb.WireType_INT64: true, pb.WireType_FLOAT32: true, pb.WireType_FLOAT64: true, pb.WireType_JSON: true}
	wireTypes = map[kind]map[pb.WireType]bool{
		kindPoint:          numbers,
		kindMeasurand:      {pb.WireType_FLOAT32: true, pb.WireType_FLOAT64: true, pb.WireType_JSON: true},
		kindGeneric:        {pb.WireType_BOOL: true, pb.WireType_UINT8: true, pb.WireType_INT16: true, pb.WireType_INT32: true, pb.WireType_UINT32: true, pb.WireType_INT64: true, pb.WireType_FLOAT32: true, pb.WireType_FLOAT64: true, pb.WireType_JSON: true, pb.WireType_STRING: true},
		kindDisturbances:   {pb.WireType_JSON: true, pb.WireType_STRING: true},
		kindDisturbance:    {pb.WireType_JSON: true, pb.WireType_STRING: true},
		kindFunction:       {pb.WireType_BOOL: true, pb.WireType_INT64: true, pb.WireType_UINT64: true, pb.WireType_FLOAT64: true, pb.WireType_DATETIME: true},
		kindIdentification: {pb.WireType_JSON: true, pb.WireType_STRING: true},
	}
)

// kods are the kinds of description a generic point reads (its option `kod`).
var kods = map[string]iec103.KOD{"": iec103.KODActualValue, "value": iec103.KODActualValue, "default": iec103.KODDefaultValue,
	"range": iec103.KODRange, "precision": iec103.KODPrecision, "factor": iec103.KODFactor, "reference": iec103.KODReference,
	"dimension": iec103.KODDimension, "description": iec103.KODDescription, "directory": kodDirectory}

// kodDirectory reads every attribute of a generic entry at once (its directory, INF 243), as JSON.
const kodDirectory iec103.KOD = 255

type Protocol struct{}

func New() *Protocol { return &Protocol{} }

func (Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "iec-103", Label: "IEC 60870-5-103", Operations: []string{"read", "write", "subscribe", "browse", "test"}}
}

func (Protocol) Validate(it *pb.Item) (string, error) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", err
	}
	if drv.Count(it) > 1 {
		return "", errors.New("an IEC 103 point is one value")
	}
	if !wireTypes[a.kind][it.GetWireType()] {
		return "", fmt.Errorf("%s is not read as %s", a.key(), strings.ToLower(it.GetWireType().String()))
	}
	if _, err := kodOf(it.GetOptionsJson()); err != nil {
		return "", err
	}
	return a.key(), nil
}

// kodOf is a generic point's kind of description.
func kodOf(raw string) (iec103.KOD, error) {
	if strings.TrimSpace(raw) == "" {
		return iec103.KODActualValue, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return 0, fmt.Errorf("the point's options: %w", err)
	}
	k, _ := m["kod"].(string)
	kod, ok := kods[k]
	if !ok {
		return 0, fmt.Errorf("no kind of description %q (value, default, range, precision, factor, reference, dimension, description or directory)", k)
	}
	return kod, nil
}

func genericKey(gin iec103.GIN, kod iec103.KOD) string {
	return fmt.Sprintf("generic/%d/%d#%d", gin.Group, gin.Entry, kod)
}

// keyOf is where an item's value is kept.
func keyOf(it *pb.Item) (string, addr, bool) {
	a, err := parse(it.GetAddress())
	if err != nil {
		return "", a, false
	}
	if a.kind == kindGeneric {
		kod, err := kodOf(it.GetOptionsJson())
		if err != nil {
			return "", a, false
		}
		return genericKey(iec103.GIN{Group: a.group, Entry: a.entry}, kod), a, true
	}
	return a.key(), a, true
}

// lines are the devices this driver talks to, by their settings: a browse or test while a connection runs shares it.
var lines iec60870.Lines[*conn]

// shared is a user's handle on a device's connection: Close releases it.
type shared struct {
	*conn
	release func() error
}

func (s shared) Close() error { return s.release() }

func (Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	if cn, release, ok := lines.Join(configJSON, func(c *conn) bool { return c.down.Load() }); ok {
		return shared{cn, release}, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	cfg, err := c.client()
	if err != nil {
		return nil, err
	}
	rw, err := c.Line.Open(ctx)
	if err != nil {
		return nil, err
	}
	cn := &conn{rw: rw, Store: iec60870.NewStore(), cfg: c, failed: make(chan error, 1), done: make(chan struct{})}
	cfg.Handler, cfg.OnState = cn.onASDU, cn.onState
	cl, err := client.New(rw, cfg)
	if err != nil {
		_ = rw.Close()
		return nil, err
	}
	cn.cl = cl
	wctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	if err := cl.WaitUp(wctx); err != nil {
		_ = cl.Close()
		return nil, fmt.Errorf("the relay did not answer on its link address %d (%s): %w", c.LinkAddress, c.Line, err)
	}
	cn.ready.Store(true)
	if c.StartGenericInterrogation {
		go cn.genericInterrogation()
	}
	go cn.run()
	go func() {
		<-cl.Done()
		if err := cl.Err(); err != nil {
			cn.fail(fmt.Errorf("the line failed: %w", err))
		}
	}()
	return shared{cn, lines.Add(configJSON, cn)}, nil
}

type conn struct {
	*iec60870.Store
	cl  *client.Client
	cfg Config
	// rw is the line (a serial port says what it saw when the link failed).
	rw io.ReadWriteCloser

	failed    chan error
	once      sync.Once
	ready     atomic.Bool
	down      atomic.Bool // the connection failed
	done      chan struct{}
	closeOnce sync.Once
}

func (c *conn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.cl.Close()
}

// Failed: the relay stopped answering, or the line failed (drv.Watcher).
func (c *conn) Failed() <-chan error { return c.failed }

func (c *conn) fail(err error) {
	c.down.Store(true)
	err = iec60870.Explain(c.rw, err)
	c.once.Do(func() { c.failed <- err })
}

// onState: a link that goes down once up has failed (the SDK opens the line again).
func (c *conn) onState(st iec103.State, err error) {
	if st == iec103.StateUp || !c.ready.Load() {
		return
	}
	if err == nil {
		err = errors.New("the relay stopped answering on its link")
	}
	c.fail(err)
}

// silent is why the relay counts as gone, or nil.
func (c *conn) silent() error {
	if c.cl.State() != iec103.StateUp {
		return errors.New("the relay stopped answering on its link")
	}
	return nil
}

// Identity: the link is up; the relay's identification when it sent one.
func (c *conn) Identity(ctx context.Context) (string, error) {
	if err := c.silent(); err != nil {
		return "", err
	}
	parts := []drv.Words{drv.Say("IEC 103 relay at link address {link} (link up)", "link", c.cfg.LinkAddress), c.cfg.Line.Words()}
	if id := c.cl.Identification(); id != nil {
		if b, ok := id.Body.(iec103.Identification); ok {
			parts = append(parts, drv.Say("{maker}, function type {function}, compatibility level {level}", "maker", strings.TrimSpace(b.Manufacturer()),
				"function", id.Fun, "level", b.COL))
		}
	}
	return drv.Identified(ctx, parts...), nil
}

// run repeats the general interrogation and the clock setting as the settings ask.
func (c *conn) run() {
	tick := func(s int) (<-chan time.Time, func()) {
		if s <= 0 {
			return nil, func() {}
		}
		t := time.NewTicker(time.Duration(s) * time.Second)
		return t.C, t.Stop
	}
	gi, stopGI := tick(c.cfg.InterrogateS)
	defer stopGI()
	cs, stopCS := tick(c.cfg.ClockSyncS)
	defer stopCS()
	for {
		select {
		case <-c.done:
			return
		case <-gi:
			ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
			_ = c.interrogate(ctx)
			cancel()
		case <-cs:
			ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
			if c.cfg.BroadcastClock {
				if c.cl.BroadcastClockSync(time.Now()) == nil {
					c.completed(fnClockSync)
				}
			} else {
				_ = c.clockSync(ctx, time.Now())
			}
			cancel()
		}
	}
}

// completed records a function's completion: its address reads as when.
func (c *conn) completed(fn string) {
	now := iec60870.NowMs()
	c.Keep(fn, iec60870.Report{Value: now, Quality: drv.QualityGood, At: now})
}

func (c *conn) interrogate(ctx context.Context) error {
	if _, err := c.cl.Interrogate(ctx); err != nil {
		return err
	}
	c.completed(fnInterrogation)
	return nil
}

func (c *conn) clockSync(ctx context.Context, t time.Time) error {
	if _, err := c.cl.ClockSync(ctx, t); err != nil {
		return err
	}
	c.completed(fnClockSync)
	return nil
}

func (c *conn) genericInterrogation() {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.timeout())
	defer cancel()
	if sets, err := c.cl.GenericInterrogation(ctx); err == nil {
		c.keepSets(sets, 0)
		c.completed(fnGenericInterrogation)
	}
}

// stamp is a time tag's time, or now for one that is not valid. A CP32Time2a (ASDUs 1, 2 and 4) carries the time of
// day only: it is placed on the day that puts it nearest now, at most an hour ahead of it (a relay's clock that runs a
// little fast) and otherwise up to a day behind.
func stamp(t cp.Timestamp, now int64) int64 {
	if t.Time.IsZero() || t.Invalid {
		return now
	}
	if t.Year() > 1 {
		return t.UnixMilli()
	}
	n := time.UnixMilli(now).In(t.Location())
	at := time.Date(n.Year(), n.Month(), n.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
	if at.Sub(n) > time.Hour {
		at = at.AddDate(0, 0, -1)
	} else if n.Sub(at) > 23*time.Hour {
		at = at.AddDate(0, 0, 1)
	}
	return at.UnixMilli()
}

func timeText(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// onASDU keeps what the relay reports: indications, measurands, its identification, generic data, its recorded
// disturbances; and records the completions it confirms.
func (c *conn) onASDU(a *iec103.ASDU) {
	now := iec60870.NowMs()
	key := pointKey(uint8(a.Fun), uint8(a.Inf))
	switch b := a.Body.(type) {
	case iec103.TimeTagged:
		if a.Cause == iec103.CauseCommandAck || a.Cause == iec103.CauseCommandNack {
			return // a command's acknowledgement: its DPI is not significant
		}
		at := stamp(b.Time, now)
		c.Keep(key, iec60870.Report{Value: int64(b.DPI), Coded: true, Quality: drv.QualityGood, At: at, Fields: map[string]any{
			"value": int64(b.DPI), "state": b.DPI.String(), "sin": int64(b.SIN), "cause": int64(a.Cause), "time": timeText(at)}})
	case iec103.RelTimeTagged:
		at := stamp(b.Time, now)
		c.Keep(key, iec60870.Report{Value: int64(b.DPI), Coded: true, Quality: drv.QualityGood, At: at, Fields: map[string]any{
			"value": int64(b.DPI), "state": b.DPI.String(), "relativeMs": int64(b.RET), "fault": int64(b.FAN), "sin": int64(b.SIN),
			"cause": int64(a.Cause), "time": timeText(at)}})
	case iec103.Measurands:
		values := make([]any, len(b.Values))
		var worst uint32 = drv.QualityGood
		for i, m := range b.Values {
			r := measurand(m, now)
			c.Keep(fmt.Sprintf("%s/%d", key, i+1), r)
			values[i] = r.Fields
			if r.Quality != drv.QualityGood && (worst == drv.QualityGood || r.Quality == drv.QualityBad) {
				worst = r.Quality
			}
		}
		if len(b.Values) > 0 {
			c.Keep(key, iec60870.Report{Value: b.Values[0].Value(), Quality: worst, At: now, Fields: map[string]any{"value": b.Values[0].Value(), "values": values}})
		}
	case iec103.RelTimeMeasurand:
		at := stamp(b.Time, now)
		c.Keep(key, iec60870.Report{Value: float64(b.SCL), Quality: drv.QualityGood, At: at, Fields: map[string]any{
			"value": float64(b.SCL), "relativeMs": int64(b.RET), "fault": int64(b.FAN), "time": timeText(at)}})
	case iec103.Identification:
		c.Keep("identification", iec60870.Report{Value: strings.TrimSpace(b.Manufacturer()), Quality: drv.QualityGood, At: now, Fields: map[string]any{
			"manufacturer": strings.TrimSpace(b.Manufacturer()), "compatibilityLevel": int64(b.COL), "software": hex.EncodeToString(b.Software[:]),
			"functionType": int64(a.Fun), "cause": int64(a.Cause)}})
	case iec103.TimeSync:
		if a.Cause == iec103.CauseTimeSync {
			c.completed(fnClockSync)
		}
	case iec103.GITermination:
		c.completed(fnInterrogation)
	case iec103.GenericData:
		if a.Inf == iec103.InfGenericGI && a.Cause == iec103.CauseGITermination {
			c.completed(fnGenericInterrogation)
		}
		c.keepSets(b.Sets, a.Cause)
	case iec103.DisturbanceList:
		c.keepFaults(uint8(a.Fun), b.Faults)
	}
}

// measurand is one measurand as a report: its fraction of the full scale; bad when the relay says it is not valid,
// uncertain on an overflow.
func measurand(m iec103.MEA, now int64) iec60870.Report {
	var q uint32 = drv.QualityGood
	switch {
	case m.Error:
		q = drv.QualityBad
	case m.Overflow:
		q = drv.QualityLastKnown
	}
	return iec60870.Report{Value: m.Value(), Quality: q, At: now, Fields: map[string]any{"value": m.Value(), "raw": int64(m.Raw), "overflow": m.Overflow, "error": m.Error}}
}

// keepSets keeps generic data sets, each under its entry and kind of description.
func (c *conn) keepSets(sets []iec103.DataSet, cause iec103.Cause) {
	now := iec60870.NowMs()
	for _, s := range sets {
		c.Keep(genericKey(s.GIN, s.KOD), genericReport(s, cause, now))
	}
}

// genericReport is a data set as a report: a text, a number or several (in the JSON), bad when it is a generic reply
// code (the relay could not give it).
func genericReport(s iec103.DataSet, cause iec103.Cause, now int64) iec60870.Report {
	v := s.Value
	f := map[string]any{"group": int64(s.GIN.Group), "entry": int64(s.GIN.Entry), "kod": int64(s.KOD), "dataType": int64(v.Type), "size": int64(v.Size)}
	var q uint32 = drv.QualityGood
	values := make([]any, 0, v.Number)
	for i := 0; i < int(v.Number); i++ {
		var x any
		var err error
		switch v.Type {
		case iec103.DataASCII:
			x = v.Text()
		case iec103.DataInt:
			x, err = v.Int(i)
		case iec103.DataFloat32, iec103.DataFloat64:
			x, err = v.Float(i)
		case iec103.DataGRC:
			n, e := v.Uint(i)
			x, err, q = int64(n), e, drv.QualityBad
			f["replyCode"] = int64(n)
		case iec103.DataDPI, iec103.DataSPI, iec103.DataUint, iec103.DataIndex, iec103.DataTextNumber, iec103.DataUFixed, iec103.DataFixed:
			var n uint64
			n, err = v.Uint(i)
			x = int64(n)
		default:
			x, err = hex.EncodeToString(v.Data), nil
		}
		if err != nil {
			x = hex.EncodeToString(v.Data)
		}
		values = append(values, x)
		if v.Type == iec103.DataASCII {
			break
		}
	}
	if cause == iec103.CauseGenericReadInvalid {
		q = drv.QualityBad
	}
	var value any
	if len(values) > 0 {
		value = values[0]
	}
	f["value"] = value
	if len(values) > 1 {
		f["values"] = values
	}
	return iec60870.Report{Value: value, Quality: q, At: now, Fields: f}
}

// keepFaults keeps a function type's list of recorded disturbances.
func (c *conn) keepFaults(fun uint8, faults []iec103.RecordedFault) {
	list := make([]any, len(faults))
	for i, f := range faults {
		list[i] = map[string]any{"fault": int64(f.FAN), "trip": f.SOF&iec103.SOFTrip != 0, "transmitting": f.SOF&iec103.SOFTM != 0,
			"test": f.SOF&iec103.SOFTest != 0, "status": int64(f.SOF), "time": timeText(f.Time.Time.UnixMilli())}
	}
	now := iec60870.NowMs()
	c.Keep(addr{kind: kindDisturbances, fun: fun}.key(), iec60870.Report{Value: int64(len(faults)), Quality: drv.QualityGood, At: now,
		Fields: map[string]any{"functionType": int64(fun), "faults": list}})
}

// Command: how a write acts (driver.Commander). A function (an interrogation, a clock synchronization; a BOOL only
// says to run it) runs when written; a point's write is a general command (ASDU 20). A generic entry's actual value
// is a setting the relay keeps.
func (Protocol) Command(it *pb.Item) drv.Command {
	a, err := parse(it.GetAddress())
	switch {
	case err != nil:
		return drv.NotCommand
	case a.kind == kindFunction:
		return drv.Trigger
	case a.kind == kindPoint:
		return drv.Control
	}
	return drv.NotCommand
}
