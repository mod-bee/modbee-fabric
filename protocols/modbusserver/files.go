// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbusserver

// Files and FIFO queues: Read File Record (20) and Write File Record (21) answer the register map's file-record points
// (a tag at a record of a file, its wire type over as many records as it takes); Read FIFO Queue (24) answers a tag that
// holds a list as the queue, oldest first. A read over a record no point has answers 0 (as a gap between registers);
// a file, or a range of records, with no point at all answers 0x02. A write covers whole writable points, and goes
// through core's one write path as any other write does.

import (
	"context"
	"encoding/json"
	"fmt"

	gomodbus "github.com/otfabric/go-modbus"
)

// recordWords reads count records of a file from record on.
func (s *Server) recordWords(cfg *compiled, file, record, count int) ([]uint16, byte) {
	f := cfg.files[file]
	if f == nil {
		return nil, ExIllegalAddress
	}
	out := make([]uint16, count)
	done := map[*Point][]uint16{}
	for i := 0; i < count; i++ {
		sl, ok := f[record+i]
		if !ok {
			continue
		}
		regs, ok := done[sl.p]
		if !ok {
			v, ex := s.value(sl.p)
			if ex != 0 {
				return nil, ex
			}
			var err error
			if regs, err = encode(sl.p, v); err != nil {
				s.Fail("answered 0x04: %v", err)
				return nil, ExDeviceFailure
			}
			done[sl.p] = regs
		}
		out[i] = regs[sl.word]
	}
	if len(done) == 0 {
		return nil, ExIllegalAddress
	}
	return out, 0
}

// HandleReadFileRecords is function 20: each sub-request's records, from the file-record points.
func (h *handler) HandleReadFileRecords(_ context.Context, req *gomodbus.ReadFileRecordsRequest) ([][]uint16, error) {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	s := (*Server)(h)
	out := make([][]uint16, 0, len(req.Requests))
	for _, r := range req.Requests {
		words, ex := s.recordWords(cfg, int(r.FileNumber), int(r.RecordNumber), int(r.RecordLength))
		if ex != 0 {
			return nil, exErr(ex)
		}
		out = append(out, words)
	}
	return out, nil
}

// HandleWriteFileRecords is function 21: each record group must cover whole writable points of its file, else nothing
// is written.
func (h *handler) HandleWriteFileRecords(ctx context.Context, req *gomodbus.WriteFileRecordsRequest) error {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return err
	}
	s := (*Server)(h)
	client := hostOf(req.ClientAddr)
	type one struct {
		p *Point
		v any
	}
	var todo []one
	for _, r := range req.Records {
		f := cfg.files[int(r.FileNumber)]
		for i := 0; i < len(r.Data); {
			sl, ok := f[int(r.RecordNumber)+i]
			if f == nil || !ok || !sl.p.Writable || sl.word != 0 || i+sl.p.span() > len(r.Data) {
				return exErr(ExIllegalAddress)
			}
			v, err := decode(sl.p, r.Data[i:i+sl.p.span()])
			if err != nil {
				s.Fail("refused a write to %s from %s: %v", sl.p.Path, client, err)
				return exErr(ExIllegalValue)
			}
			todo = append(todo, one{sl.p, v})
			i += sl.p.span()
		}
	}
	for _, w := range todo {
		if ex := s.write(ctx, w.p, w.v, client); ex != 0 {
			return exErr(ex)
		}
	}
	return nil
}

// HandleReadFIFOQueue is function 24: the list the queue's tag holds, each value one register of its wire type.
func (h *handler) HandleReadFIFOQueue(_ context.Context, req *gomodbus.FIFOQueueRequest) ([]uint16, error) {
	cfg, err := h.begin(req.ClientAddr, req.UnitID)
	if err != nil {
		return nil, err
	}
	s := (*Server)(h)
	p := cfg.fifos[int(req.Addr)]
	if p == nil {
		return nil, exErr(ExIllegalAddress)
	}
	v, ex := s.value(p)
	if ex != 0 {
		return nil, exErr(ex)
	}
	list, err := listOf(v)
	if err != nil {
		s.Fail("answered 0x04 for %s: %v", p.Path, err)
		return nil, exErr(ExDeviceFailure)
	}
	if len(list) > maxFIFO {
		s.Fail("answered 0x03 for %s: its list has %d values, a FIFO queue at most %d", p.Path, len(list), maxFIFO)
		return nil, exErr(ExIllegalValue)
	}
	out := make([]uint16, 0, len(list))
	for _, x := range list {
		regs, err := encode(p, x)
		if err != nil {
			s.Fail("answered 0x04 for %s: %v", p.Path, err)
			return nil, exErr(ExDeviceFailure)
		}
		out = append(out, regs[0])
	}
	return out, nil
}

// listOf is a tag's value as a list: a JSON array, or its text.
func listOf(v any) ([]any, error) {
	switch x := v.(type) {
	case []any:
		return x, nil
	case string:
		var out []any
		if err := json.Unmarshal([]byte(x), &out); err != nil {
			return nil, fmt.Errorf("its value is not a list")
		}
		return out, nil
	}
	return nil, fmt.Errorf("its value is not a list")
}
