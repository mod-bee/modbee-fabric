// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	oadr "github.com/otfabric/go-openadr"
)

func parseConfig(configJSON string) (Config, error) {
	var c Config
	if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
		return c, fmt.Errorf("the connection's settings: %w", err)
	}
	return c, c.check()
}

// reportValue is a written value as a report payload holds it.
func reportValue(v *pb.Value) (oadr.Value, error) {
	x, err := drv.FromValue(v)
	if err != nil {
		return oadr.Value{}, errors.New("no value to report")
	}
	switch n := x.(type) {
	case bool:
		return oadr.Bool(n), nil
	case string:
		return oadr.String(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return oadr.Value{}, errors.New("a report value is a finite number")
		}
		return oadr.Number(n), nil
	case int64:
		return oadr.Number(float64(n)), nil
	case uint64:
		return oadr.Number(float64(n)), nil
	}
	return oadr.Value{}, errors.New("a report value is a number, a bool or text")
}

// report sends one written value to the VTN: a payload of the point's report type, in this VEN's report on the
// program's event under way (or its latest event), for the point's resource, in the interval under way. The report
// is made the first time and updated after, keeping what it already holds.
func (c *conn) report(ctx context.Context, w *pb.WriteItem) error {
	p, err := parse(w.GetItem().GetAddress())
	if err != nil {
		return err
	}
	if p.kind != kindReport {
		return errors.New("only a report point is written: what the VTN publishes is read")
	}
	v, err := reportValue(w.GetValue())
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Second)
	c.mu.Lock()
	prog := c.model.program(p.program)
	if prog == nil {
		c.mu.Unlock()
		return fmt.Errorf("the VTN has no program %q this VEN may see", p.program)
	}
	ev, ivID := c.model.reportOn(prog.ID, now)
	if ev == nil {
		c.mu.Unlock()
		return fmt.Errorf("program %q has no event to report on", p.program)
	}
	var rep oadr.Report
	for _, r := range c.model.reports {
		if r.EventID == ev.ID && r.ClientName == c.cfg.VenName {
			rep = r
			break
		}
	}
	c.mu.Unlock()

	if rep.ID == "" {
		rep = oadr.Report{EventID: ev.ID, ClientName: c.cfg.VenName}
		if c.cfg.Version == string(oadr.Version301) {
			rep.ProgramID = prog.ID // a 3.0.1 report names its program; a 3.1.0 one has only its event
		}
	}
	put(&rep, p, ivID, now, v)
	var sent oadr.Report
	if rep.ID == "" {
		sent, err = c.ven.CreateReport(ctx, rep)
	} else {
		sent, err = c.ven.UpdateReport(ctx, rep)
	}
	if err != nil {
		return explain(err, c.cfg)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, r := range c.model.reports {
		if r.ID == sent.ID {
			c.model.reports[i] = sent
			return nil
		}
	}
	c.model.reports = append(c.model.reports, sent)
	return nil
}

// reportOn is the event a report of the program is about, and the interval: the event under way, else the latest.
func (m *model) reportOn(programID string, t time.Time) (*oadr.Event, int32) {
	if r := m.now(programID, "", t); r != nil {
		return r.event, r.IntervalID
	}
	var latest *oadr.Event
	for i := range m.events {
		e := &m.events[i]
		if e.ProgramID == programID && (latest == nil || e.Created.After(latest.Created)) {
			latest = e
		}
	}
	return latest, 0
}

// put sets one payload in a report: the point's resource, the interval of that ID, the payload of that type.
func put(rep *oadr.Report, p point, ivID int32, at time.Time, v oadr.Value) {
	has := false
	for _, d := range rep.PayloadDescriptors {
		has = has || d.PayloadType == p.payload
	}
	if !has {
		rep.PayloadDescriptors = append(rep.PayloadDescriptors, oadr.ReportPayloadDescriptor{PayloadType: p.payload})
	}
	res := resourceOf(rep, p.resourceName())
	if res == nil {
		rep.Resources = append(rep.Resources, oadr.ReportResource{ResourceName: p.resourceName()})
		res = &rep.Resources[len(rep.Resources)-1]
	}
	var iv *oadr.Interval
	for i := range res.Intervals {
		if res.Intervals[i].ID == ivID {
			iv = &res.Intervals[i]
		}
	}
	if iv == nil {
		res.Intervals = append(res.Intervals, oadr.Interval{ID: ivID})
		iv = &res.Intervals[len(res.Intervals)-1]
	}
	iv.IntervalPeriod = &oadr.IntervalPeriod{Start: &at}
	for i := range iv.Payloads {
		if iv.Payloads[i].Type == p.payload {
			iv.Payloads[i].Values = []oadr.Value{v}
			return
		}
	}
	iv.Payloads = append(iv.Payloads, oadr.ValuesMap{Type: p.payload, Values: []oadr.Value{v}})
}

// Browse lists the programs this VEN may see, and under each its points: what its events carry, and the reports
// they ask for.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	c.mu.Lock()
	m := c.model
	c.mu.Unlock()
	from := strings.TrimSpace(req.GetFrom())
	if from == "" {
		for _, p := range m.programs {
			if err := send(&pb.BrowseNode{Address: "program/" + escape(p.Name), Name: p.Name, HasChildren: true, Description: describe(p)}); err != nil {
				return err
			}
		}
		return nil
	}
	name, ok := strings.CutPrefix(from, "program/")
	if !ok || strings.Contains(name, "/") {
		return fmt.Errorf("%q is not a program to browse", from)
	}
	ns, err := names([]string{name})
	if err != nil {
		return err
	}
	prog := m.program(ns[0])
	if prog == nil {
		return fmt.Errorf("the VTN has no program %q this VEN may see", ns[0])
	}
	nodes := []*pb.BrowseNode{
		{Address: point{kind: kindActive, program: prog.Name}.address(), Name: "Event under way", Readable: true, WireType: pb.WireType_BOOL},
		{Address: point{kind: kindEvent, program: prog.Name}.address(), Name: "Event name", Readable: true, WireType: pb.WireType_STRING},
		{Address: point{kind: kindSchedule, program: prog.Name}.address(), Name: "Schedule", Readable: true, WireType: pb.WireType_JSON},
	}
	payloads, reports := typesOf(m, *prog)
	for _, t := range payloads {
		nodes = append(nodes,
			&pb.BrowseNode{Address: point{kind: kindValue, program: prog.Name, payload: t}.address(), Name: t, Readable: true, WireType: pb.WireType_FLOAT64},
			&pb.BrowseNode{Address: point{kind: kindNext, program: prog.Name, payload: t}.address(), Name: t + " (next)", Readable: true, WireType: pb.WireType_FLOAT64})
	}
	for _, t := range reports {
		nodes = append(nodes, &pb.BrowseNode{Address: point{kind: kindReport, program: prog.Name, payload: t}.address(), Name: t + " (report)",
			Readable: true, Writable: true, WireType: pb.WireType_FLOAT64})
	}
	for _, n := range nodes {
		n.Parent = from
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

func describe(p oadr.Program) string {
	if len(p.Descriptions) > 0 {
		return p.Descriptions[0].URL
	}
	return ""
}

// typesOf: the payload types a program's descriptors and events carry, and the report types its events ask for.
func typesOf(m model, p oadr.Program) (payloads, reports []string) {
	seenP, seenR := map[string]bool{}, map[string]bool{}
	addP := func(t string) {
		if t != "" && !seenP[t] {
			seenP[t] = true
			payloads = append(payloads, t)
		}
	}
	addR := func(t string) {
		if t != "" && !seenR[t] {
			seenR[t] = true
			reports = append(reports, t)
		}
	}
	for _, d := range p.PayloadDescriptors {
		switch x := d.(type) {
		case oadr.EventPayloadDescriptor:
			addP(x.PayloadType)
		case oadr.ReportPayloadDescriptor:
			addR(x.PayloadType)
		}
	}
	for _, e := range m.events {
		if e.ProgramID != p.ID {
			continue
		}
		for _, d := range e.PayloadDescriptors {
			addP(d.PayloadType)
		}
		for _, iv := range e.Intervals {
			for _, pl := range iv.Payloads {
				addP(pl.Type)
			}
		}
		for _, d := range e.ReportDescriptors {
			addR(d.PayloadType)
		}
	}
	return payloads, reports
}
