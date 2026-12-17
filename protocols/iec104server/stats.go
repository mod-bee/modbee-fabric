// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec104server

import (
	"sort"
	"sync"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/iec60870server"
)

// Session is a controlling station's connection as the status shows it.
type Session struct {
	Address string `json:"address"`
	Group   string `json:"group"`
	Started bool   `json:"started"`
	Since   string `json:"since"`
	// TLS is the common name of its TLS certificate; Secure the one of its IEC 62351-5 association ("" without).
	TLS    *string `json:"tls"`
	Secure *string `json:"secure"`
	id     uint64
}

// Queue is a redundancy group's event queue: events queued or not yet acknowledged, and those dropped when it was full.
type Queue struct {
	Group   string `json:"group"`
	Pending int    `json:"pending"`
	Dropped uint64 `json:"dropped"`
}

// Status is what the server reports to core every five seconds.
type Status struct {
	Sessions []Session `json:"sessions"`
	Queues   []Queue   `json:"queues"`
	iec60870server.Counts
}

type stats struct {
	iec60870server.Stats
	mu       sync.Mutex
	sessions map[uint64]*Session
}

func newStats() stats { return stats{sessions: map[uint64]*Session{}} }

func (s *stats) session(id uint64, addr, group string, started bool, tls, secure string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.sessions[id]
	if cur == nil {
		cur = &Session{Address: addr, Group: group, Since: time.Now().UTC().Format(time.RFC3339), id: id}
		s.sessions[id] = cur
	}
	cur.Started = started
	if tls != "" {
		cur.TLS = &tls
	}
	if secure != "" {
		cur.Secure = &secure
	}
}

func (s *stats) gone(id uint64) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *stats) status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Status{Sessions: []Session{}, Queues: []Queue{}, Counts: s.Counts()}
	for _, x := range s.sessions {
		out.Sessions = append(out.Sessions, *x)
	}
	sort.Slice(out.Sessions, func(i, j int) bool { return out.Sessions[i].id < out.Sessions[j].id })
	return out
}
