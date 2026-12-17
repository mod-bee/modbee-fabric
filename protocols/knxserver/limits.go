// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package knxserver

// A transmitting row's deadband and minimum interval (Point.Deadband, Point.MinIntervalMs). A row with neither sends
// every change of its group object's bytes (server.go putLocked), as it always has. A row with one or both:
//   - deadband: a change of a number is sent only once it is at least the deadband away from the value last sent, so a
//     slow drift is sent when it has added up to the deadband; a smaller change only sets the group object (a read
//     answers it);
//   - minimum interval: a change less than the interval after the last group write waits; when the interval ends the
//     group object's newest value goes, unless it is what was last sent, or (with a deadband) still inside it. The bus
//     ends on the true value, at most one write per interval.
//
// Nothing was sent yet (after start, or a row made new by a map change): the first change is sent at once, as without
// them. "Sent" is the group write handed to the pacer (pace.go), which may hold it a little while others go; a client's
// write the group object took is the bus's value too, and the next change is measured from it.

import (
	"math"
	"slices"
	"time"
)

// offerLocked decides a changed value of a row that has a deadband or a minimum interval. mu is held.
func (s *Server) offerLocked(sv *served, raw []byte) {
	pt := sv.obj.pt
	if sv.sent == nil {
		s.sendLocked(sv, raw)
		return
	}
	if !s.newsLocked(sv, raw) {
		return
	}
	if iv := pt.interval(); iv > 0 {
		if wait := time.Until(sv.sentAt.Add(iv)); wait > 0 {
			if sv.held == nil {
				sv.held = time.AfterFunc(wait, func() { s.release(sv) })
			}
			return
		}
	}
	s.sendLocked(sv, raw)
}

// newsLocked is whether a value is news to the bus: not the bytes last sent, and, with a deadband, at least the
// deadband away from them. mu is held.
func (s *Server) newsLocked(sv *served, raw []byte) bool {
	if string(raw) == string(sv.sent) {
		return false
	}
	db := sv.obj.pt.Deadband
	if db <= 0 {
		return true
	}
	now, ok := sv.obj.srv.Number(raw)
	was, ok2 := sv.obj.srv.Number(sv.sent)
	if !ok || !ok2 {
		return true
	}
	// within a millionth of the deadband: a datapoint type's steps (0.01 of DPT 9) are not exact in binary
	return math.Abs(now-was) >= db*(1-1e-6)
}

// release ends a row's interval: its newest value goes when it is news, the row still transmits, and its value is good.
func (s *Server) release(sv *served) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sv.held = nil
	if s.ks == nil || s.byGroup[sv.obj.srv.Group()] != sv || !sv.obj.pt.Transmit || !sv.ok {
		return
	}
	raw, had := sv.g.Raw()
	if !had || !s.newsLocked(sv, raw) {
		return
	}
	s.sendLocked(sv, raw)
}

// took: a client's group write (or another device's response) the group object takes is the bus's value; a deadband
// measures the next change from it.
func (s *Server) took(sv *served, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byGroup[sv.obj.srv.Group()] == sv && sv.sent != nil {
		sv.sent = slices.Clone(data)
	}
}
