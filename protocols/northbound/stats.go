// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package northbound

import (
	"sort"
	"sync"
	"time"
)

// ClientView is one connected client: the address the status shows, since when, how many requests it made, and the
// id a command names it by (end this connection) when the server takes such commands.
type ClientView struct {
	ID       string    `json:"id,omitempty"`
	Address  string    `json:"address"`
	Since    time.Time `json:"since"`
	Requests int64     `json:"requests"`
}

// ErrorView is the last error, and when.
type ErrorView struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// Status is how a server role is doing, as it posts it to core's /status: its clients, its requests (in the last
// minute and in all), the requests answered with the protocol's error, the connections refused, the last error. A
// server counts what its protocol calls one request (a Modbus request, an S7 read or write item).
type Status struct {
	Clients           []ClientView `json:"clients"`
	RequestsPerMinute int64        `json:"requestsPerMinute"`
	Requests          int64        `json:"requests"`
	Exceptions        int64        `json:"exceptions"`
	Refused           int64        `json:"refused"`
	LastError         *ErrorView   `json:"lastError"`
}

type client struct {
	shown    string
	since    time.Time
	requests int64
}

// Stats counts a server role's clients and requests; safe for concurrent use. The zero value is not ready: NewStats.
type Stats struct {
	mu         sync.Mutex
	clients    map[string]*client // by the connection's own address (host:port)
	ids        map[string]string  // the command id of a connection, by its own address
	perSecond  [60]int64          // requests in each second of the last minute
	second     int64              // the unix second perSecond's head is
	requests   int64
	exceptions int64
	refused    int64
	last       *ErrorView
	now        func() time.Time
}

// NewStats is a server role's counters, with no client and nothing counted.
func NewStats() *Stats {
	return &Stats{clients: map[string]*client{}, ids: map[string]string{}, now: time.Now}
}

// Join records a client connected on conn (the connection's own address, host:port, unique while it is open), shown
// in the status as shown (its host, or conn itself).
func (s *Stats) Join(conn, shown string) {
	s.mu.Lock()
	s.clients[conn] = &client{shown: shown, since: s.now()}
	s.mu.Unlock()
}

// Leave records that the client on conn disconnected.
func (s *Stats) Leave(conn string) {
	s.mu.Lock()
	delete(s.clients, conn)
	delete(s.ids, conn)
	s.mu.Unlock()
}

// SetID names the connection conn for commands (a server's own connection number); it may come before or after Join.
func (s *Stats) SetID(conn, id string) {
	s.mu.Lock()
	s.ids[conn] = id
	s.mu.Unlock()
}

// roll moves the minute's window to now (seconds that passed with no request count zero).
func (s *Stats) roll(now int64) {
	if now-s.second >= 60 {
		s.perSecond = [60]int64{}
	} else {
		for t := s.second + 1; t <= now; t++ {
			s.perSecond[t%60] = 0
		}
	}
	s.second = now
}

// Request counts one request, and the client's on conn (a connection that is not joined counts in the totals only).
func (s *Stats) Request(conn string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll(s.now().Unix())
	s.perSecond[s.second%60]++
	s.requests++
	if c := s.clients[conn]; c != nil {
		c.requests++
	}
}

// Exception counts a request answered with the protocol's error (a Modbus exception, an S7 item return code).
func (s *Stats) Exception() {
	s.mu.Lock()
	s.exceptions++
	s.mu.Unlock()
}

// Refuse counts a connection the server refused (not on the allowlist, too many clients).
func (s *Stats) Refuse() {
	s.mu.Lock()
	s.refused++
	s.mu.Unlock()
}

// Fail records the last error; false when it is the one already recorded (a server logs it once, not per request).
func (s *Stats) Fail(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	same := s.last != nil && s.last.Message == msg
	s.last = &ErrorView{At: s.now().UTC(), Message: msg}
	return !same
}

// View is the status now, its clients oldest first.
func (s *Stats) View() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll(s.now().Unix())
	out := Status{Clients: []ClientView{}, Requests: s.requests, Exceptions: s.exceptions, Refused: s.refused}
	for _, n := range s.perSecond {
		out.RequestsPerMinute += n
	}
	for conn, c := range s.clients {
		out.Clients = append(out.Clients, ClientView{ID: s.ids[conn], Address: c.shown, Since: c.since.UTC(), Requests: c.requests})
	}
	sort.SliceStable(out.Clients, func(i, j int) bool { return out.Clients[i].Since.Before(out.Clients[j].Since) })
	if s.last != nil {
		l := *s.last
		out.LastError = &l
	}
	return out
}
