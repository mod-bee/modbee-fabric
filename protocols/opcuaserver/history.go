// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

// Historical Access (Part 11) from the gateway's own history: a tag that keeps its history on the gateway is
// Historizing, and HistoryRead reads its samples from core (raw, with bounds and continuation points; at time,
// interpolated as Part 11 says; processed, every Part 13 aggregate, which the library calculates from the raw
// samples). The history is the gateway's: no client inserts, replaces or deletes a sample.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-opcua/server/aggregate"
	"github.com/otfabric/go-opcua/ua"
)

const (
	// historyPage is the most samples one HistoryRead response holds without a count of its own.
	historyPage = 1000
	// historyAtTimeMax is the most samples an at-time read takes from core.
	historyAtTimeMax = 10000
	continuationTag  = "modbee:"
)

type history struct{ s *Server }

type historyRow struct {
	Time      string `json:"time"`
	Value     *any   `json:"value"`
	ValueJSON any    `json:"valueJson"`
	Quality   int    `json:"quality"`
}

// historyTag is the tag whose history a node reads, or nil when it has none to read.
func (h *history) historyTag(nid *ua.NodeID) *tag {
	t := h.s.tagOf(nid)
	if t == nil || !t.History || !h.s.settings().History {
		return nil
	}
	return t
}

// rows reads a tag's samples from core between from and to (both included), in order, from offset.
func (h *history) rows(t *tag, from, to time.Time, desc bool, limit, offset int) ([]*ua.DataValue, int, error) {
	q := url.Values{}
	q.Set("tagId", t.ID)
	q.Set("from", strconv.FormatInt(from.UnixMilli(), 10))
	q.Set("to", strconv.FormatInt(to.UnixMilli(), 10))
	q.Set("order", map[bool]string{true: "desc", false: "asc"}[desc])
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	var out struct {
		Rows  []historyRow `json:"rows"`
		Total int          `json:"total"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestBudget)
	defer cancel()
	if err := h.s.cfg.Core.Call(ctx, http.MethodGet, "/history?"+q.Encode(), nil, &out); err != nil {
		return nil, 0, err
	}
	dvs := make([]*ua.DataValue, 0, len(out.Rows))
	for _, r := range out.Rows {
		at, err := time.Parse(time.RFC3339Nano, r.Time)
		if err != nil {
			continue
		}
		var v any
		if r.ValueJSON != nil {
			v = r.ValueJSON
		} else if r.Value != nil {
			v = *r.Value
		}
		dv := &ua.DataValue{
			EncodingMask:    ua.DataValueStatusCode | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
			Status:          statusOf(r.Quality),
			SourceTimestamp: at, ServerTimestamp: at,
		}
		if vv := variantOf(t.DataType, v); vv != nil {
			dv.EncodingMask |= ua.DataValueValue
			dv.Value = vv
		}
		dvs = append(dvs, dv)
	}
	return dvs, out.Total, nil
}

// bound is the sample nearest a time on one side (before: at or before it), or a Bad_BoundNotFound value at the time.
func (h *history) bound(t *tag, at time.Time, before bool) *ua.DataValue {
	var dvs []*ua.DataValue
	var err error
	if before {
		dvs, _, err = h.rows(t, time.UnixMilli(0), at, true, 1, 0)
	} else {
		dvs, _, err = h.rows(t, at, time.UnixMilli(1<<53/1000), false, 1, 0)
	}
	if err == nil && len(dvs) == 1 {
		return dvs[0]
	}
	return &ua.DataValue{EncodingMask: ua.DataValueStatusCode | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
		Status: ua.StatusBadBoundNotFound, SourceTimestamp: at, ServerTimestamp: at}
}

func historyResult(status ua.StatusCode, cp []byte, dvs []*ua.DataValue) *ua.HistoryReadResult {
	return &ua.HistoryReadResult{StatusCode: status, ContinuationPoint: cp, HistoryData: ua.NewExtensionObject(&ua.HistoryData{DataValues: dvs})}
}

// ReadRaw reads a tag's samples (OPC UA Part 11, raw history): forwards from startTime, or backwards when endTime is before it
// or only endTime and a count are given; at most numValues (a page without one) with a continuation point for more.
func (h *history) ReadRaw(nid *ua.NodeID, start, end time.Time, numValues uint32, returnBounds bool, cp []byte) (*ua.HistoryReadResult, error) {
	t := h.historyTag(nid)
	if t == nil {
		return &ua.HistoryReadResult{StatusCode: ua.StatusBadHistoryOperationUnsupported}, nil
	}
	if start.IsZero() && (end.IsZero() || numValues == 0) || end.IsZero() && numValues == 0 {
		return &ua.HistoryReadResult{StatusCode: ua.StatusBadHistoryOperationInvalid}, nil
	}
	offset := 0
	if len(cp) > 0 {
		n, err := strconv.Atoi(strings.TrimPrefix(string(cp), continuationTag))
		if !strings.HasPrefix(string(cp), continuationTag) || err != nil || n < 0 {
			return &ua.HistoryReadResult{StatusCode: ua.StatusBadContinuationPointInvalid}, nil
		}
		offset = n
	}
	desc := !start.IsZero() && !end.IsZero() && end.Before(start) || start.IsZero()
	var from, to time.Time
	switch {
	case start.IsZero():
		from, to = time.UnixMilli(0), end
	case end.IsZero():
		from, to = start, time.UnixMilli(1<<53/1000)
	case desc:
		from, to = end, start
	default:
		from, to = start, end
	}
	limit := historyPage
	if numValues > 0 && int(numValues) < limit {
		limit = int(numValues)
	}
	dvs, total, err := h.rows(t, from, to, desc, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("the history of %s: %w", t.Path, err)
	}
	var next []byte
	if offset+len(dvs) < total {
		next = []byte(continuationTag + strconv.Itoa(offset+len(dvs)))
	}
	if returnBounds {
		// The bounding values: the sample before the first time and after the last, in the read's direction.
		if offset == 0 && !start.IsZero() {
			dvs = append([]*ua.DataValue{h.bound(t, start.Add(step(!desc)), !desc)}, dvs...)
		}
		if next == nil && !end.IsZero() {
			dvs = append(dvs, h.bound(t, end.Add(step(desc)), desc))
		}
	}
	status := ua.StatusOK
	if len(dvs) == 0 {
		status = ua.StatusGoodNoData
	}
	return historyResult(status, next, dvs), nil
}

// step is a millisecond back (before) or on, so a bound is not the sample of the time itself.
func step(before bool) time.Duration {
	if before {
		return -time.Millisecond
	}
	return time.Millisecond
}

// ReleaseContinuation: a continuation point is the offset of the next sample; nothing is held for it.
func (h *history) ReleaseContinuation([]byte) {}

// ReadAtTime is the value of a tag at each time (OPC UA Part 11, history at times): the sample of that time, or one interpolated from
// the samples around it.
func (h *history) ReadAtTime(nid *ua.NodeID, times []time.Time, useSimpleBounds bool) (*ua.HistoryReadResult, error) {
	t := h.historyTag(nid)
	if t == nil {
		return &ua.HistoryReadResult{StatusCode: ua.StatusBadHistoryOperationUnsupported}, nil
	}
	if len(times) == 0 {
		return historyResult(ua.StatusGoodNoData, nil, nil), nil
	}
	lo, hi := times[0], times[0]
	for _, at := range times {
		if at.Before(lo) {
			lo = at
		}
		if at.After(hi) {
			hi = at
		}
	}
	raw, _, err := h.rows(t, lo, hi, false, historyAtTimeMax, 0)
	if err != nil {
		return nil, fmt.Errorf("the history of %s: %w", t.Path, err)
	}
	if b := h.bound(t, lo.Add(-time.Millisecond), true); b.Status != ua.StatusBadBoundNotFound {
		raw = append([]*ua.DataValue{b}, raw...)
	}
	if b := h.bound(t, hi.Add(time.Millisecond), false); b.Status != ua.StatusBadBoundNotFound {
		raw = append(raw, b)
	}
	return historyResult(ua.StatusOK, nil, aggregate.ValuesAt(raw, times, aggregate.DefaultConfig(), useSimpleBounds)), nil
}
