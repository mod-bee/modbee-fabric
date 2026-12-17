// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870server

import (
	"fmt"
	"sync"
	"time"
)

// ClockSync is the last clock synchronisation: when, by whom, and how far its time was from the gateway's.
type ClockSync struct {
	At       string `json:"at"`
	OffsetMs int64  `json:"offsetMs"`
	By       string `json:"by"`
}

// LastError is the last thing that went wrong.
type LastError struct {
	At      string `json:"at"`
	Message string `json:"message"`
}

// Counts are what a server counted since it started, as its status reports them.
type Counts struct {
	Requests      uint64     `json:"requests"`
	Commands      uint64     `json:"commands"`
	Refused       uint64     `json:"refused"`
	LastClockSync *ClockSync `json:"lastClockSync"`
	LastError     *LastError `json:"lastError"`
}

// Stats counts a server's requests, commands and refusals, and keeps its last clock synchronisation and error.
type Stats struct {
	mu sync.Mutex
	c  Counts
}

func (s *Stats) Request() { s.mu.Lock(); s.c.Requests++; s.mu.Unlock() }
func (s *Stats) Command() { s.mu.Lock(); s.c.Commands++; s.mu.Unlock() }
func (s *Stats) Refuse()  { s.mu.Lock(); s.c.Refused++; s.mu.Unlock() }

// Fail notes an error for the status, and logs it.
func (s *Stats) Fail(logf func(string, ...any), format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	s.mu.Lock()
	s.c.LastError = &LastError{At: time.Now().UTC().Format(time.RFC3339), Message: msg}
	s.mu.Unlock()
	if logf != nil {
		logf("%s", msg)
	}
}

// ClockSync notes a clock synchronisation to time t by a controlling station.
func (s *Stats) ClockSync(t time.Time, by string) {
	s.mu.Lock()
	s.c.LastClockSync = &ClockSync{At: time.Now().UTC().Format(time.RFC3339), OffsetMs: t.Sub(time.Now()).Milliseconds(), By: by}
	s.mu.Unlock()
}

// Counts are the counts now.
func (s *Stats) Counts() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c
}
