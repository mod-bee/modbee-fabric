// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	gomodbus "github.com/otfabric/go-modbus"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Browse lists what a Modbus device says about itself — its identification objects ("device-id"), under
// "diagnostics" the serial-line values it answers (exception status, diagnostic counters and commands, event
// counter and log, server id) and, on a SunSpec connection, under "sunspec" its models, groups and points
// (sunspec_browse.go). Plain registers have no names on Modbus: they are not listed.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	b := &browser{c: c, ctx: ctx, send: send, limit: int(req.GetLimit())}
	err := b.children(strings.TrimSpace(req.GetFrom()), max(int(req.GetDepth()), 1))
	if errors.Is(err, errFull) {
		return nil
	}
	return err
}

var errFull = errors.New("the browse's limit is reached")

type browser struct {
	c     *conn
	ctx   context.Context
	send  func(*pb.BrowseNode) error
	limit int
	sent  int
	ids   map[int]string
	idsOk bool
	diag  []*pb.BrowseNode
	asked bool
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

func (b *browser) children(from string, depth int) error {
	var nodes []*pb.BrowseNode
	switch from {
	case "":
		if ids, err := b.identification(); err != nil {
			return err
		} else if len(ids) > 0 {
			nodes = append(nodes, &pb.BrowseNode{Address: "device-id", Name: "Device identification", HasChildren: true,
				Description: "Read Device Identification (43 / 14)"})
		}
		if d, err := b.diagnostics(); err != nil {
			return err
		} else if len(d) > 0 {
			nodes = append(nodes, &pb.BrowseNode{Address: "diagnostics", Name: "Diagnostics", HasChildren: true,
				Description: "The serial-line functions the device answers (7, 8, 11, 12, 17)"})
		}
		if s, err := b.sunspecRoot(); err != nil {
			return err
		} else if s != nil {
			nodes = append(nodes, s)
		}
	case "device-id":
		ids, err := b.identification()
		if err != nil {
			return err
		}
		keys := make([]int, 0, len(ids))
		for k := range ids {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			a := Address{Unit: -1, Table: DeviceID, Number: k}
			name := objectNames[k]
			if name == "" {
				name = fmt.Sprintf("object %d", k)
			}
			nodes = append(nodes, &pb.BrowseNode{Address: a.String(), Name: name, Parent: from, Readable: true,
				WireType: pb.WireType_STRING, Description: ids[k]})
		}
	case "diagnostics":
		d, err := b.diagnostics()
		if err != nil {
			return err
		}
		nodes = d
	default:
		if from == "sunspec" || strings.HasPrefix(from, "sunspec:") {
			s, err := b.sunspecChildren(from)
			if err != nil {
				return err
			}
			nodes = s
		}
	}
	for _, n := range nodes {
		if err := b.node(n, depth); err != nil {
			return err
		}
	}
	return nil
}

// identification: the unit's identification objects (none when it does not answer them).
func (b *browser) identification() (map[int]string, error) {
	if b.idsOk {
		return b.ids, nil
	}
	b.idsOk = true
	ids, err := b.c.identification(b.ctx, b.c.unit)
	if err != nil && !refused(b.c.failed(err)) && !unanswered(err) {
		return nil, err
	}
	b.ids = ids
	return ids, nil
}

// diagnostics asks the unit each serial-line function once and lists the values of those it answers.
func (b *browser) diagnostics() ([]*pb.BrowseNode, error) {
	if b.asked {
		return b.diag, nil
	}
	b.asked = true
	cl, u := b.c.line.cl, b.c.unit
	answered := func(err error) (bool, error) {
		if err == nil {
			return true, nil
		}
		if refused(b.c.failed(err)) || unanswered(err) {
			return false, nil
		}
		return false, err
	}
	add := func(addr, name, desc string, wt pb.WireType, read, write bool) {
		b.diag = append(b.diag, &pb.BrowseNode{Address: addr, Name: name, Parent: "diagnostics", Readable: read, Writable: write, WireType: wt, Description: desc})
	}
	_, err := cl.ReadExceptionStatus(b.ctx, u)
	if ok, err := answered(err); err != nil {
		return nil, err
	} else if ok {
		add("exception-status", "Exception status", "the eight exception status outputs (7)", pb.WireType_UINT8, true, false)
	}
	_, err = cl.DiagnosticRegister(b.ctx, u)
	if ok, err := answered(err); err != nil {
		return nil, err
	} else if ok {
		names := make([]string, 0, len(diagnostics))
		for n := range diagnostics {
			names = append(names, n)
		}
		slices.SortFunc(names, func(x, y string) int { return int(diagnostics[x].sub) - int(diagnostics[y].sub) })
		for _, n := range names {
			d := diagnostics[n]
			wt := pb.WireType_UINT16
			if n == "loopback" || (d.command && n != "ascii-delimiter") {
				wt = pb.WireType_BOOL
			} else if n == "ascii-delimiter" {
				wt = pb.WireType_UINT8
			}
			add("diagnostic:"+n, n, d.help+" (8)", wt, !d.command, d.command)
		}
	}
	_, err = cl.GetCommEventCounter(b.ctx, u)
	if ok, err := answered(err); err != nil {
		return nil, err
	} else if ok {
		add("comm-event:count", "count", commEvents["count"]+" (11)", pb.WireType_UINT16, true, false)
		add("comm-event:status", "status", commEvents["status"]+" (11)", pb.WireType_UINT16, true, false)
	}
	_, err = cl.GetCommEventLog(b.ctx, u)
	if ok, err := answered(err); err != nil {
		return nil, err
	} else if ok {
		add("comm-event:messages", "messages", commEvents["messages"], pb.WireType_UINT16, true, false)
		add("comm-event:log", "log", commEvents["log"], pb.WireType_JSON, true, false)
	}
	_, err = cl.ReportServerID(b.ctx, u)
	if ok, err := answered(err); err != nil {
		return nil, err
	} else if ok {
		add("server-id", "Server id", "Report Server ID (17): its data and run indicator", pb.WireType_JSON, true, false)
	}
	return b.diag, nil
}

// unanswered: a function the device leaves unanswered, or answers with something that is not its answer (a late
// reply to an earlier request): browsing does not list it, and the client's next request goes on a fresh connection.
func unanswered(err error) bool {
	for _, e := range []error{gomodbus.ErrRequestTimedOut, gomodbus.ErrProtocolError, gomodbus.ErrBadCRC, gomodbus.ErrBadLRC, gomodbus.ErrShortFrame, gomodbus.ErrBadUnitID} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// discovery is what finding devices asks besides the line: the unit ids to try.
type discovery struct {
	UnitFrom int `json:"unitFrom"`
	UnitTo   int `json:"unitTo"`
	// FindSunspec: each unit that answers is asked for a SunSpec model chain (unset: yes).
	FindSunspec *bool `json:"findSunspec"`
}

// Discover finds the units on a line (a serial port, or behind a serial server or a Modbus TCP gateway): each unit id
// in the range is asked for a holding register, and one that answers — a refusal is an answer — is a device, named by
// its identification when it has one. Unless the discovery says not to, a unit that answered is asked for a SunSpec
// model chain at the usual base addresses: one that has it comes back as a SunSpec connection, named by its common
// model (manufacturer, model, version, serial number). A unit that stays quiet costs the connection's timeout (500 ms unless it sets
// one); the scan ends with the request's time.
func (p *Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	raw := req.GetConfigJson()
	if strings.TrimSpace(raw) == "" {
		raw = "{}"
	}
	c, err := parseConfig(raw)
	if err != nil {
		return err
	}
	var d discovery
	_ = json.Unmarshal([]byte(raw), &d)
	var base map[string]any
	if err := json.Unmarshal([]byte(raw), &base); err != nil {
		return err
	}
	delete(base, "unitFrom")
	delete(base, "unitTo")
	delete(base, "findSunspec")
	findSunspec := d.FindSunspec == nil || *d.FindSunspec
	lo, hi := p.unitRange(c)
	from, to := max(lo, nonZero(d.UnitFrom, max(lo, 1))), min(hi, nonZero(d.UnitTo, 247))
	if c.UnitID == nil {
		one := from
		c.UnitID = &one
	}
	e, _, err := p.endpoint(c)
	if err != nil {
		return err
	}
	wait := time.Duration(nonZero(c.TimeoutMs, 500)) * time.Millisecond
	ln, err := openLine(ctx, e, lineOptions{timeout: wait}, p.typ == "modbus-rtu")
	if err != nil {
		return err
	}
	defer ln.leave()
	for u := from; u <= to && ctx.Err() == nil; u++ {
		pctx, cancel := context.WithTimeout(ctx, wait)
		r, err := ln.cl.ProbeFunction(pctx, uint8(u), gomodbus.FCReadHoldingRegisters)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		// A gateway's own exceptions (no path, no answer from the unit) say the unit is not there.
		if r.Outcome != gomodbus.ProbeSupported && (r.Outcome != gomodbus.ProbeException || r.ExceptionCode == 0x0A || r.ExceptionCode == 0x0B) {
			continue
		}
		name := drv.Say("Modbus unit {unit}", "unit", u)
		desc := drv.Say("answered Read Holding Registers")
		if r.Outcome == gomodbus.ProbeException {
			desc = drv.Say("answered, refusing holding register 1")
		}
		ictx, cancel := context.WithTimeout(ctx, wait)
		if di, err := ln.cl.ReadDeviceIdentification(ictx, uint8(u), gomodbus.DeviceIDBasic, 0); err == nil {
			var parts []string
			for _, o := range di.Objects {
				if v := strings.TrimSpace(o.Value); v != "" {
					parts = append(parts, v)
				}
			}
			if len(parts) > 0 {
				name = drv.Say("{device} (unit {unit})", "device", strings.Join(parts, " "), "unit", u)
			}
		}
		cancel()
		cfg := map[string]any{}
		for k, v := range base {
			cfg[k] = v
		}
		cfg["unitId"] = u
		if findSunspec {
			if sc, sn, ok := sunspecFound(ctx, ln.cl, uint8(u), wait); ok {
				for k, v := range sc {
					cfg[k] = v
				}
				if desc.Message == "answered Read Holding Registers" {
					desc = drv.Say("a SunSpec device: answered Read Holding Registers")
				} else {
					desc = drv.Say("a SunSpec device: answered, refusing holding register 1")
				}
				if sn != "" {
					name = drv.Say("{device} (unit {unit})", "device", sn, "unit", u)
				}
			}
		}
		js, _ := json.Marshal(cfg)
		if err := send(drv.Found(drv.Named(&pb.DiscoveredDevice{ConfigJson: string(js)}, name), desc, drv.Say("unit scan of {url}", "url", e.url))); err != nil {
			return err
		}
	}
	return nil
}
