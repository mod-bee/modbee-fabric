// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// What browse walks: the stations heard from ("" lists them), a station's points, functions and file directory
// ("47"), and a directory ("47/file", or "47/file/<object address>" for a subdirectory).
var (
	browseStation = regexp.MustCompile(`^(\d{1,5})$`)
	browseFiles   = regexp.MustCompile(`^(\d{1,5})/file(?:/(\d{1,8}))?$`)
)

// Browse lists what a station holds: its points as a general and a counter interrogation give them, with the type
// each comes in, its functions, and its files.
func (c *Conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	if err := c.silent(); err != nil {
		return err
	}
	b := &browser{c: c, ctx: ctx, send: send, limit: int(req.GetLimit())}
	depth := int(req.GetDepth())
	if depth == 0 {
		depth = 1
	}
	from := req.GetFrom()
	if from == "" {
		return b.stations(depth)
	}
	if m := browseStation.FindStringSubmatch(from); m != nil {
		ca, err := strconv.ParseUint(m[1], 10, 16)
		if err != nil || ca == 0 || ca == 65535 {
			return fmt.Errorf("%q is not a station's common address (1 to 65534)", from)
		}
		return b.station(asdu.CommonAddr(ca), depth)
	}
	if m := browseFiles.FindStringSubmatch(from); m != nil {
		ca, err := strconv.ParseUint(m[1], 10, 16)
		if err != nil || ca == 0 || ca == 65535 {
			return fmt.Errorf("%q is not a station's common address (1 to 65534)", from)
		}
		dir, _ := strconv.ParseUint(m[2], 10, 32)
		return b.files(asdu.CommonAddr(ca), asdu.IOA(dir), from, depth)
	}
	return fmt.Errorf("%q is not a station (47) or a station's files (47/file)", from)
}

type browser struct {
	c     *Conn
	ctx   context.Context
	send  func(*pb.BrowseNode) error
	limit int
	sent  int
}

var errLimit = errors.New("the browse limit is reached")

func (b *browser) node(n *pb.BrowseNode) error {
	if b.limit > 0 && b.sent >= b.limit {
		return errLimit
	}
	b.sent++
	return b.send(n)
}

func (b *browser) done(err error) error {
	if errors.Is(err, errLimit) {
		return nil
	}
	return err
}

// stations: a general interrogation of every station names them.
func (b *browser) stations(depth int) error {
	ctx, cancel := context.WithTimeout(b.ctx, longRequest)
	defer cancel()
	b.c.settled(time.Now().Add(longRequest)) // one under way would refuse a second
	answers, _ := b.c.st.Interrogate(ctx, b.c.broadcast(), asdu.QOIStation)
	found := map[asdu.CommonAddr]bool{}
	for _, a := range answers {
		found[a.CommonAddr] = true
	}
	for _, ca := range b.c.stations() {
		found[ca] = true
	}
	cas := make([]asdu.CommonAddr, 0, len(found))
	for ca := range found {
		if ca != b.c.broadcast() && ca != asdu.Broadcast {
			cas = append(cas, ca)
		}
	}
	sort.Slice(cas, func(i, j int) bool { return cas[i] < cas[j] })
	for _, ca := range cas {
		n := &pb.BrowseNode{Address: strconv.Itoa(int(ca)), Name: fmt.Sprintf("Station %d", ca), HasChildren: true,
			Description: "A station (common address): its points, functions and files"}
		if err := b.node(n); err != nil {
			return b.done(err)
		}
		if depth > 1 {
			if err := b.station(ca, depth-1); err != nil {
				return b.done(err)
			}
		}
	}
	return nil
}

// station: the points a general and a counter interrogation of it report, its functions and its directory.
func (b *browser) station(ca asdu.CommonAddr, depth int) error {
	ctx, cancel := context.WithTimeout(b.ctx, longRequest)
	defer cancel()
	type point struct {
		ioa asdu.IOA
		typ asdu.TypeID
	}
	seen := map[asdu.IOA]asdu.TypeID{}
	b.c.settled(time.Now().Add(longRequest))
	gi, _ := b.c.st.Interrogate(ctx, ca, asdu.QOIStation)
	ci, _ := b.c.st.CounterInterrogate(ctx, ca, asdu.CounterGeneral, asdu.FreezeRead)
	for _, a := range append(gi, ci...) {
		if a.CommonAddr != ca {
			continue
		}
		for _, o := range a.Objects {
			if _, ok := decode(o, 0); ok && o.Address() != 0 {
				seen[o.Address()] = a.Type
			}
		}
	}
	points := make([]point, 0, len(seen))
	for ioa, t := range seen {
		points = append(points, point{ioa, t})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].ioa < points[j].ioa })
	parent := strconv.Itoa(int(ca))
	for _, p := range points {
		// Writable when a write has a command to send: the one that answers the type the station reports it as.
		_, noCommand := commandOf(p.typ, wireOf(p.typ))
		n := &pb.BrowseNode{Address: pointKey(ca, p.ioa), Name: fmt.Sprintf("%d (%s)", p.ioa, p.typ), Parent: parent,
			Readable: true, Writable: noCommand == nil, WireType: wireOf(p.typ), Count: 1, Description: describe(p.typ)}
		if err := b.node(n); err != nil {
			return b.done(err)
		}
	}
	for _, f := range []struct{ fn, what string }{
		{fnInterrogation, "Write a group (1 to 16, 0 the whole station) to interrogate it; it reads as when it last completed."},
		{fnCounterInterrogation, "Write 0 to read the counters, 1 to freeze, 2 to freeze and reset, 3 to reset them; it reads as when it last completed."},
		{fnClockSync, "Write anything to set the station's clock to the gateway's; it reads as when it last completed."},
		{fnTest, "Write anything to send a test command; it reads as when it last completed."},
		{fnResetProcess, "Write 1 to reset the process, 2 to reset its pending events; it reads as when it last completed."},
		{fnSwitchover, "Write anything to move data transfer to the next redundant path; it reads as when it last completed."},
		{fnDelay, "Write anything to measure the line's delay and send it to the station; it reads as when it last completed."},
	} {
		if b.c.opt.Features.serves(addr{kind: kindFunction, ca: ca, fn: f.fn}, "") != nil {
			continue
		}
		n := &pb.BrowseNode{
			Address: addr{kind: kindFunction, ca: ca, fn: f.fn}.key(), Name: f.fn, Parent: parent, Readable: true,
			Writable: true, WireType: pb.WireType_INT64, Count: 1, Description: f.what}
		if err := b.node(n); err != nil {
			return b.done(err)
		}
	}
	if !b.c.opt.Features.Files {
		return nil
	}
	dir := parent + "/file"
	if err := b.node(&pb.BrowseNode{Address: dir, Name: "Files", Parent: parent, HasChildren: true, Description: "The station's file directory"}); err != nil {
		return b.done(err)
	}
	if depth > 1 {
		return b.done(b.files(ca, 0, dir, depth-1))
	}
	return nil
}

// files: a directory's files (bytes, read and written whole) and subdirectories. A station without a directory
// lists none.
func (b *browser) files(ca asdu.CommonAddr, dir asdu.IOA, parent string, depth int) error {
	ctx, cancel := context.WithTimeout(b.ctx, longRequest)
	defer cancel()
	files, ok := b.c.st.(Files)
	if !ok {
		return nil
	}
	entries, err := files.ListFiles(ctx, ca, dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.Status&asdu.FileIsDirectory != 0 {
			sub := fmt.Sprintf("%d/file/%d", ca, e.IOA)
			if err := b.node(&pb.BrowseNode{Address: sub, Name: fmt.Sprintf("Directory %d", e.Name), Parent: parent, HasChildren: true}); err != nil {
				return b.done(err)
			}
			if depth > 1 {
				if err := b.files(ca, e.IOA, sub, depth-1); err != nil {
					return b.done(err)
				}
			}
			continue
		}
		a := addr{kind: kindFile, ca: ca, ioa: e.IOA, name: e.Name}
		n := drv.Described(&pb.BrowseNode{Address: a.key(), Name: fmt.Sprintf("File %d at %d", e.Name, e.IOA), Parent: parent, Readable: true,
			Writable: true, WireType: pb.WireType_BYTES, Count: 1}, drv.Say("{bytes} bytes", "bytes", e.Length))
		if !e.Time.Time.IsZero() {
			n.Description += ", made " + e.Time.Time.UTC().Format("2006-01-02 15:04:05 UTC")
		}
		if err := b.node(n); err != nil {
			return b.done(err)
		}
	}
	return nil
}

// describe says what a point of this type identification is.
func describe(t asdu.TypeID) string {
	switch wireOf(t) {
	case pb.WireType_BOOL:
		return "Single point"
	case pb.WireType_UINT8:
		return "Double point: 1 OFF, 2 ON (0 and 3: the station cannot tell)"
	case pb.WireType_INT8:
		return "Step position, -64 to 63"
	case pb.WireType_UINT32:
		return "Bitstring of 32 bits"
	case pb.WireType_INT16:
		return "Measured value, scaled"
	case pb.WireType_INT32:
		return "Integrated total (a counter)"
	case pb.WireType_UINT16:
		return "16 packed single points with change detection"
	case pb.WireType_JSON:
		return "Protection equipment event"
	}
	if t == asdu.M_ME_NA_1 || t == asdu.M_ME_TA_1 || t == asdu.M_ME_TD_1 || t == asdu.M_ME_ND_1 {
		return "Measured value, normalized (-1 to 1)"
	}
	return "Measured value, floating point"
}
