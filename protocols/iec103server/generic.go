// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec103server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/server"
)

// textSize is the octets of a text entry (OS8ASCII), padded with blanks.
const textSize = 16

// entry is a generic data entry of the map: its row and its value as generic data.
func (s *Server) entry(gin iec103.GIN) (Point, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.cfg.Points {
		if p.Kind == KindGeneric && p.Group == int(gin.Group) && p.Entry == int(gin.Entry) {
			return p, true
		}
	}
	return Point{}, false
}

// genericValue is a row's tag value as generic data: a bool and an int as integers, a float as R32.23, a text as
// OS8ASCII of textSize characters; ok is false while it is not known or not good.
func (s *Server) genericValue(p Point) (iec103.Value, bool) {
	s.mu.Lock()
	v := s.values[p.TagID]
	s.mu.Unlock()
	if !v.good() {
		return iec103.Value{}, false
	}
	switch p.DataType {
	case "string":
		t, _ := v.v.(string)
		if len(t) > textSize {
			t = t[:textSize]
		}
		return iec103.ASCII(t + strings.Repeat(" ", textSize-len(t))), true
	case "float":
		n, ok := number(v.v)
		return iec103.Float32s(float32(n)), ok
	case "bool":
		n, ok := number(v.v)
		return iec103.Uints(iec103.DataUint, 1, uint64(n)), ok
	}
	n, ok := number(v.v)
	return iec103.Ints(4, int64(n)), ok
}

// description is a row's description: its tag's path, as many characters as one entry carries.
func description(p Point) iec103.Value {
	d := p.Path
	if len(d) > 64 {
		d = d[len(d)-64:]
	}
	return iec103.ASCII(d)
}

// set answers one item of a read: the entry's actual value or description; an entry, a kind of description or a value
// the station does not have, its generic reply code (ok false).
func (s *Server) set(it iec103.Item) (iec103.DataSet, bool) {
	p, ok := s.entry(it.GIN)
	if !ok {
		return iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: iec103.Reply(iec103.GRCInvalidGIN)}, false
	}
	switch it.KOD {
	case iec103.KODActualValue:
		if v, ok := s.genericValue(p); ok {
			return iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: v}, true
		}
		return iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: iec103.Reply(iec103.GRCNotAvailable)}, false
	case iec103.KODDescription:
		return iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: description(p)}, true
	}
	return iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: iec103.Reply(iec103.GRCNotExist)}, false
}

// groups are the generic entries of the map by group, in the map's order.
func (s *Server) groups() ([]uint8, map[uint8][]Point) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var order []uint8
	by := map[uint8][]Point{}
	for _, p := range s.cfg.Points {
		if p.Kind != KindGeneric {
			continue
		}
		g := uint8(p.Group)
		if _, ok := by[g]; !ok {
			order = append(order, g)
		}
		by[g] = append(by[g], p)
	}
	return order, by
}

// genericRead answers a generic command (ASDU 21): the headings of the groups (240), the entries of a group (241),
// the directory of an entry (243), entries' values or descriptions (244), the general interrogation of generic data
// (245).
func (s *Server) genericRead(lib *server.Server, a *iec103.ASDU) {
	gc, ok := a.Body.(iec103.GenericCommand)
	if !ok {
		s.st.Refuse()
		return
	}
	switch a.Inf {
	case iec103.InfReadHeadings:
		order, _ := s.groups()
		sets := make([]iec103.DataSet, 0, len(order))
		for _, g := range order {
			sets = append(sets, iec103.DataSet{GIN: iec103.GIN{Group: g}, KOD: iec103.KODDescription, Value: iec103.ASCII(fmt.Sprintf("GROUP %d", g))})
		}
		_ = lib.GenericAnswer(a, iec103.CauseGenericReadValid, sets...)
	case iec103.InfReadGroup:
		_, by := s.groups()
		var sets []iec103.DataSet
		valid := true
		for _, it := range gc.Items {
			rows, ok := by[it.GIN.Group]
			if !ok {
				sets, valid = append(sets, iec103.DataSet{GIN: it.GIN, KOD: it.KOD, Value: iec103.Reply(iec103.GRCInvalidGIN)}), false
				continue
			}
			for _, p := range rows {
				ds, ok := s.set(iec103.Item{GIN: iec103.GIN{Group: uint8(p.Group), Entry: uint8(p.Entry)}, KOD: it.KOD})
				sets, valid = append(sets, ds), valid && ok
			}
		}
		_ = lib.GenericAnswer(a, readCause(valid), sets...)
	case iec103.InfReadDirectory:
		if len(gc.Items) == 0 {
			s.st.Refuse()
			return
		}
		gin := gc.Items[0].GIN
		p, ok := s.entry(gin)
		if !ok {
			s.st.Refuse()
			_ = lib.GenericIdentAnswer(a, iec103.CauseGenericReadInvalid, gin, iec103.DescElement{KOD: iec103.KODNone, Value: iec103.Reply(iec103.GRCInvalidGIN)})
			return
		}
		elems := []iec103.DescElement{{KOD: iec103.KODDescription, Value: description(p)}}
		if v, ok := s.genericValue(p); ok {
			elems = append([]iec103.DescElement{{KOD: iec103.KODActualValue, Value: v}}, elems...)
		}
		_ = lib.GenericIdentAnswer(a, iec103.CauseGenericReadValid, gin, elems...)
	case iec103.InfReadEntry:
		var sets []iec103.DataSet
		valid := true
		for _, it := range gc.Items {
			ds, ok := s.set(it)
			sets, valid = append(sets, ds), valid && ok
		}
		if !valid {
			s.st.Refuse()
		}
		_ = lib.GenericAnswer(a, readCause(valid), sets...)
	case iec103.InfGenericGI:
		order, by := s.groups()
		var sets []iec103.DataSet
		for _, g := range order {
			for _, p := range by[g] {
				if v, ok := s.genericValue(p); ok {
					sets = append(sets, iec103.DataSet{GIN: iec103.GIN{Group: g, Entry: uint8(p.Entry)}, KOD: iec103.KODActualValue, Value: v})
				}
			}
		}
		_ = lib.AnswerGenericGI(a, sets...)
	default:
		s.st.Refuse()
		_ = lib.GenericAnswer(a, iec103.CauseGenericReadInvalid)
	}
}

func readCause(valid bool) iec103.Cause {
	if valid {
		return iec103.CauseGenericReadValid
	}
	return iec103.CauseGenericReadInvalid
}

// genericWrite answers generic data in the control direction (ASDU 10): a write with confirmation (249) is checked
// and confirmed (cause 44) without writing; a write (248) or a write with execution (250) goes through core's write
// path, acknowledged (cause 40) when every entry was written; an abort (251) is acknowledged. An entry that is not
// writable, or a value that does not fit its tag, is answered negatively (cause 41) with its reply code.
func (s *Server) genericWrite(lib *server.Server, a *iec103.ASDU) {
	gd, ok := a.Body.(iec103.GenericData)
	if !ok {
		s.st.Refuse()
		return
	}
	if a.Inf == iec103.InfWriteAbort {
		_ = lib.GenericAnswer(a, iec103.CauseGenericWriteAck)
		return
	}
	if a.Inf != iec103.InfWriteEntry && a.Inf != iec103.InfWriteConfirm && a.Inf != iec103.InfWriteExecute {
		s.st.Refuse()
		_ = lib.GenericAnswer(a, iec103.CauseGenericWriteNack)
		return
	}
	type write struct {
		p Point
		v any
	}
	var writes []write
	for _, ds := range gd.Sets {
		p, ok := s.entry(ds.GIN)
		code := iec103.GRCAck
		var v any
		var err error
		switch {
		case !ok:
			code = iec103.GRCInvalidGIN
		case !p.Writable:
			code = iec103.GRCReadOnly
		case ds.KOD != iec103.KODActualValue:
			code = iec103.GRCNotExist
		default:
			if v, err = tagValue(p, ds.Value); err != nil {
				code = iec103.GRCOutOfRange
			}
		}
		if code != iec103.GRCAck {
			s.st.Refuse()
			_ = lib.GenericAnswer(a, iec103.CauseGenericWriteNack, iec103.DataSet{GIN: ds.GIN, KOD: ds.KOD, Value: iec103.Reply(code)})
			return
		}
		writes = append(writes, write{p, v})
	}
	if a.Inf == iec103.InfWriteConfirm {
		_ = lib.GenericAnswer(a, iec103.CauseGenericWriteConf, gd.Sets...)
		return
	}
	go func() {
		for _, w := range writes {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			res, err := s.core.Write(ctx, w.p.TagID, w.v, s.run.Status().Peer)
			cancel()
			if err == nil && !res.OK {
				err = errors.New(res.Error)
			}
			if err != nil {
				s.st.Refuse()
				s.Fail("a generic write of %s refused: %v", w.p.Path, err)
				_ = lib.GenericAnswer(a, iec103.CauseGenericWriteNack, iec103.DataSet{GIN: iec103.GIN{Group: uint8(w.p.Group), Entry: uint8(w.p.Entry)},
					KOD: iec103.KODActualValue, Value: iec103.Reply(iec103.GRCNotAvailable)})
				return
			}
			s.st.Command()
			if res.Quality != 0 {
				s.mu.Lock()
				s.values[w.p.TagID] = value{v: res.Value, q: res.Quality}
				s.mu.Unlock()
			}
		}
		_ = lib.GenericAnswer(a, iec103.CauseGenericWriteAck)
	}()
}

// tagValue is generic data as the row's tag takes it.
func tagValue(p Point, v iec103.Value) (any, error) {
	if p.DataType == "string" {
		if v.Type != iec103.DataASCII {
			return nil, errors.New("not a text")
		}
		return strings.TrimRight(v.Text(), " "), nil
	}
	var n float64
	switch v.Type {
	case iec103.DataFloat32, iec103.DataFloat64:
		f, err := v.Float(0)
		if err != nil {
			return nil, err
		}
		n = f
	case iec103.DataInt:
		i, err := v.Int(0)
		if err != nil {
			return nil, err
		}
		n = float64(i)
	case iec103.DataUint, iec103.DataSPI, iec103.DataDPI:
		u, err := v.Uint(0)
		if err != nil {
			return nil, err
		}
		n = float64(u)
	default:
		return nil, fmt.Errorf("generic data of type %d", v.Type)
	}
	switch p.DataType {
	case "bool":
		if n != 0 && n != 1 {
			return nil, errors.New("a bool is 0 or 1")
		}
		return n == 1, nil
	case "int":
		if n != math.Trunc(n) {
			return nil, errors.New("an int is a whole number")
		}
		return int64(n), nil
	}
	return n, nil
}
