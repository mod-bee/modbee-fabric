// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode"

	gomodbus "github.com/otfabric/go-modbus"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// point is one item of a read that is not in the data tables: its place in the read, its address and unit, and the
// registers it takes.
type point struct {
	i  int
	it *pb.Item
	a  Address
	u  uint8
	n  int
}

// answers keeps what one read asked each unit, so points that share an answer (the identification objects, the
// event counter and status) cost one request.
type answers map[string]answer

type answer struct {
	v   any
	err error
}

func (s answers) get(u uint8, what string, f func() (any, error)) (any, error) {
	k := fmt.Sprintf("%d|%s", u, what)
	if a, ok := s[k]; ok {
		return a.v, a.err
	}
	v, err := f()
	s[k] = answer{v, err}
	return v, err
}

// loopbackData is what the loopback test sends and expects back.
const loopbackData = 0xA55A

// readFunctions reads the points that are not in the data tables. A refusal makes the point bad; any other failure
// is the connection's.
func (c *conn) readFunctions(ctx context.Context, pts []point, out []*pb.Value) error {
	cl := c.line.cl
	got := answers{}
	var files []point
	for _, p := range pts {
		if p.a.Table == FileRecord {
			files = append(files, p)
			continue
		}
		var v any
		var err error
		switch p.a.Table {
		case FIFOQueue:
			var regs []uint16
			if regs, err = cl.ReadFIFOQueue(ctx, p.u, uint16(p.a.Number-1)); err == nil {
				v, err = fifoValue(p.it, regs)
			}
		case DeviceID:
			var objs any
			if objs, err = got.get(p.u, "device-id", func() (any, error) { return c.identification(ctx, p.u) }); err == nil {
				s, ok := objs.(map[int]string)[p.a.Number]
				v, err = s, missing(ok, p.a)
			}
		case ExceptionStatus:
			var st any
			if st, err = got.get(p.u, "exception-status", func() (any, error) { return cl.ReadExceptionStatus(ctx, p.u) }); err == nil {
				v = number(p.it, uint16(st.(uint8)))
			}
		case Diagnostic:
			v, err = c.diagnostic(ctx, p)
		case CommEvent:
			v, err = c.commEvent(ctx, got, p)
		case ServerID:
			var r any
			if r, err = got.get(p.u, "server-id", func() (any, error) { return cl.ReportServerID(ctx, p.u) }); err == nil {
				v, err = serverID(p.it, p.a, r.(*gomodbus.ReportServerIDResponse))
			}
		}
		if err = c.place(p, v, err, out); err != nil {
			return err
		}
	}
	return c.readFiles(ctx, files, out)
}

// place puts a point's value (or its refusal) into the read's answer; a failure that is not the device's answer is
// returned.
func (c *conn) place(p point, v any, err error, out []*pb.Value) error {
	ts := time.Now().UnixMilli()
	if err != nil {
		if err = c.failed(err); !refused(err) && !isMissing(err) {
			return err
		}
		out[p.i] = drv.Bad(p.it.GetItemId(), drv.QualityBad, ts)
		return nil
	}
	out[p.i] = drv.ToValue(p.it.GetItemId(), v, ts)
	return nil
}

// errMissing: the device answered, without the value (an identification object it does not have, an empty queue).
type errMissing struct{ what string }

func (e errMissing) Error() string { return e.what + ": the device does not have it" }

func missing(ok bool, a Address) error {
	if ok {
		return nil
	}
	return errMissing{a.String()}
}

func isMissing(err error) bool { _, ok := err.(errMissing); return ok }

// identification reads every identification object the unit has: its extended stream (which a device answers with
// the objects of its own conformity level).
func (c *conn) identification(ctx context.Context, u uint8) (map[int]string, error) {
	di, err := c.line.cl.ReadAllDeviceIdentification(ctx, u)
	if err != nil {
		return nil, err
	}
	out := map[int]string{}
	for _, o := range di.Objects {
		out[int(o.ID)] = o.Value
	}
	return out, nil
}

// fifoValue: the queue's registers as the point reads them (at most its count; one register: the first, when the
// queue is not empty).
func fifoValue(it *pb.Item, regs []uint16) (any, error) {
	n := drv.Count(it)
	if len(regs) > n {
		regs = regs[:n]
	}
	vals := make([]any, len(regs))
	for i, r := range regs {
		vals[i] = number(it, r)
	}
	if n == 1 {
		if len(vals) == 0 {
			return nil, errMissing{"the FIFO queue is empty"}
		}
		return vals[0], nil
	}
	return vals, nil
}

// number reads a 16-bit value (a counter, a status) as the point's wire type, or one of its bits.
func number(it *pb.Item, r uint16) any {
	switch it.GetWireType() {
	case pb.WireType_BOOL:
		if b := it.GetBitIndex(); b >= 0 {
			return (r>>uint(b))&1 == 1
		}
		return r != 0
	case pb.WireType_INT8:
		return int64(int8(r))
	case pb.WireType_UINT8:
		return uint64(r & 0xFF)
	case pb.WireType_INT16:
		return int64(int16(r))
	case pb.WireType_INT32, pb.WireType_INT64:
		return int64(r)
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		return float64(r)
	}
	return uint64(r)
}

func (c *conn) diagnostic(ctx context.Context, p point) (any, error) {
	d := diagnostics[p.a.Name]
	if d.command {
		return nil, errMissing{p.a.String() + " is a command (written, not read)"}
	}
	if p.a.Name == "loopback" {
		back, err := c.line.cl.DiagnosticLoopback(ctx, p.u, loopbackData)
		return back == loopbackData, err
	}
	r, err := c.line.cl.Diagnostics(ctx, p.u, gomodbus.DiagnosticSubFunction(d.sub), []byte{0, 0})
	if err != nil {
		return nil, err
	}
	if len(r.Data) < 2 {
		return nil, errMissing{p.a.String()}
	}
	return number(p.it, uint16(r.Data[0])<<8|uint16(r.Data[1])), nil
}

func (c *conn) commEvent(ctx context.Context, got answers, p point) (any, error) {
	if p.a.Name == "count" || p.a.Name == "status" {
		r, err := got.get(p.u, "comm-event-counter", func() (any, error) { return c.line.cl.GetCommEventCounter(ctx, p.u) })
		if err != nil {
			return nil, err
		}
		cr := r.(*gomodbus.CommEventCounterResponse)
		return number(p.it, map[bool]uint16{true: cr.EventCount, false: cr.Status}[p.a.Name == "count"]), nil
	}
	r, err := got.get(p.u, "comm-event-log", func() (any, error) { return c.line.cl.GetCommEventLog(ctx, p.u) })
	if err != nil {
		return nil, err
	}
	l := r.(*gomodbus.CommEventLogResponse)
	if p.a.Name == "messages" {
		return number(p.it, l.MessageCount), nil
	}
	events := make([]int, len(l.Events))
	for i, e := range l.Events {
		events[i] = int(e)
	}
	return map[string]any{"status": l.Status, "eventCount": l.EventCount, "messageCount": l.MessageCount, "events": events}, nil
}

// serverID: the Report Server ID answer as the point reads it — all of it (json), its data (bytes, or text) or its run
// indicator (bool). The run indicator is the byte after the device's server id, so it is read only where the point
// names the id's length (a device may send more data after it); a byte that is neither OFF nor ON is not a value.
func serverID(it *pb.Item, a Address, r *gomodbus.ReportServerIDResponse) (any, error) {
	switch it.GetWireType() {
	case pb.WireType_BOOL:
		on, ok := r.RunIndicator(a.Number)
		if !ok {
			return nil, errMissing{"the server id's run indicator"}
		}
		return on, nil
	case pb.WireType_BYTES:
		return append([]byte{}, r.Data...), nil
	case pb.WireType_STRING:
		return text(r.Data), nil
	}
	out := map[string]any{"data": hex.EncodeToString(r.Data), "text": text(r.Data)}
	if a.Number >= 0 && a.Number < len(r.Data) {
		id, more := r.Data[:a.Number], r.Data[a.Number+1:]
		out["id"], out["idText"] = hex.EncodeToString(id), text(id)
		out["additional"] = hex.EncodeToString(more)
		if on, ok := r.RunIndicator(a.Number); ok {
			out["running"] = on
		}
	}
	return out, nil
}

// text: the printable characters of a device's bytes.
func text(b []byte) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 128 && unicode.IsPrint(r) {
			return r
		}
		return -1
	}, string(b)))
}

// fileBudget: what one Read File Record request and its answer carry — 35 sub-requests, 245 bytes of answer (two per
// sub-request and two per register).
const (
	fileSubRequests = 35
	fileAnswerBytes = 245
)

// readFiles reads the file record points, as many of a unit's in one request as it carries.
func (c *conn) readFiles(ctx context.Context, pts []point, out []*pb.Value) error {
	for len(pts) > 0 {
		u := pts[0].u
		var group, later []point
		size := 0
		for _, p := range pts {
			if p.u != u || len(group) == fileSubRequests || size+2+2*p.n > fileAnswerBytes {
				later = append(later, p)
				continue
			}
			group = append(group, p)
			size += 2 + 2*p.n
		}
		reqs := make([]gomodbus.FileRecordRequest, len(group))
		for i, p := range group {
			reqs[i] = gomodbus.FileRecordRequest{FileNumber: uint16(p.a.File), RecordNumber: uint16(p.a.Number), RecordLength: uint16(p.n)}
		}
		recs, err := c.line.cl.ReadFileRecords(ctx, u, reqs)
		for i, p := range group {
			var v any
			perr := err
			if perr == nil {
				if i >= len(recs) || len(recs[i]) < p.n {
					perr = errMissing{p.a.String()}
				} else {
					v, perr = c.decode(p.it, recs[i][:p.n])
					if perr != nil {
						perr = errMissing{p.a.String() + ": " + perr.Error()}
					}
				}
			}
			if err := c.place(p, v, perr, out); err != nil {
				return err
			}
		}
		pts = later
	}
	return nil
}

// command runs a diagnostic command written to its point.
func (c *conn) command(ctx context.Context, u uint8, a Address, v any) error {
	cl := c.line.cl
	if a.Name == "ascii-delimiter" {
		f, ok := v.(float64)
		if i, isInt := v.(int64); isInt {
			f, ok = float64(i), true
		}
		if !ok || f < 0 || f > 255 || f != float64(int(f)) {
			return refuse("the ASCII delimiter is a character's code, 0 to 255")
		}
		_, err := cl.Diagnostics(ctx, u, gomodbus.DiagChangeASCIIInputDelimiter, []byte{byte(f), 0})
		return c.failed(err)
	}
	on, err := drv.Truthy(v)
	if err != nil {
		return refuse("%v", err)
	}
	switch a.Name {
	case "restart-communications":
		data := []byte{0, 0}
		if on {
			data = []byte{0xFF, 0} // and clear the event log
		}
		_, err = cl.Diagnostics(ctx, u, gomodbus.DiagRestartCommunications, data)
		return c.failed(err)
	}
	if !on {
		return refuse("write true to run %s", a)
	}
	switch a.Name {
	case "force-listen-only":
		return c.failed(cl.DiagnosticForceListenOnlyMode(ctx, u))
	case "clear-counters":
		return c.failed(cl.DiagnosticClearCounters(ctx, u))
	case "clear-overrun-counter":
		return c.failed(cl.DiagnosticClearOverrunCounterAndFlag(ctx, u))
	}
	return refuse("%s is not a command", a)
}
