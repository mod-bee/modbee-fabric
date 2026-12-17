// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3server

import (
	"net"
	"sort"
	"sync"
	"time"

	dnp3 "github.com/otfabric/go-dnp3"
	"github.com/otfabric/go-dnp3/app"
)

// MasterView is one connected master.
type MasterView struct {
	Address  string    `json:"address"`
	Since    time.Time `json:"since"`
	Requests int64     `json:"requests"`
}

// ErrorView is the last error, and when.
type ErrorView struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// Status is how the outstation is doing: its masters, its requests in the last minute, the commands it took and
// refused, its last time synchronization and its last error.
type Status struct {
	Masters           []MasterView `json:"masters"`
	RequestsPerMinute int64        `json:"requestsPerMinute"`
	Requests          int64        `json:"requests"`
	Commands          int64        `json:"commands"`
	Refused           int64        `json:"refused"`
	LastTimeSync      *time.Time   `json:"lastTimeSync"`
	LastError         *ErrorView   `json:"lastError"`
}

type master struct {
	since    time.Time
	requests int64
}

// stats counts what the outstations see (dnp3.Metrics: called on the protocol path, never blocks long).
type stats struct {
	dnp3.NopMetrics
	mu        sync.Mutex
	masters   map[string]*master
	perSecond [60]int64 // requests in each second of the last minute
	second    int64     // the unix second perSecond's head is
	requests  int64
	commands  int64
	refused   int64
	timeSync  *time.Time
	last      *ErrorView
}

func newStats() *stats { return &stats{masters: map[string]*master{}} }

func (s *stats) OnConnect(remote net.Addr) {
	if remote == nil {
		return
	}
	s.mu.Lock()
	if s.masters[remote.String()] == nil {
		s.masters[remote.String()] = &master{since: time.Now()}
	}
	s.mu.Unlock()
}

func (s *stats) OnDisconnect(remote net.Addr, _ error) {
	if remote == nil {
		return
	}
	s.mu.Lock()
	delete(s.masters, remote.String())
	s.mu.Unlock()
}

func (s *stats) OnFragmentReceived(remote net.Addr, _ *app.Fragment, _ int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll(time.Now().Unix())
	s.perSecond[s.second%60]++
	s.requests++
	if remote == nil {
		return
	}
	m := s.masters[remote.String()]
	if m == nil { // UDP has no connection: a master is who sends
		m = &master{since: time.Now()}
		s.masters[remote.String()] = m
	}
	m.requests++
}

func (s *stats) OnDecodeError(remote net.Addr, err error) {
	who := "a master"
	if remote != nil {
		who = remote.String()
	}
	s.fail("a request from " + who + " was not understood: " + err.Error())
}

// roll moves the minute's window to now (seconds that passed with no request count zero).
func (s *stats) roll(now int64) {
	if now-s.second >= 60 {
		s.perSecond = [60]int64{}
	} else {
		for t := s.second + 1; t <= now; t++ {
			s.perSecond[t%60] = 0
		}
	}
	s.second = now
}

func (s *stats) command(ok bool) {
	s.mu.Lock()
	s.commands++
	if !ok {
		s.refused++
	}
	s.mu.Unlock()
}

func (s *stats) synced(t time.Time) {
	s.mu.Lock()
	t = t.UTC()
	s.timeSync = &t
	s.mu.Unlock()
}

// fail records the last error; false when it is the one already recorded (it is logged once, not per request).
func (s *stats) fail(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	same := s.last != nil && s.last.Message == msg
	s.last = &ErrorView{At: time.Now().UTC(), Message: msg}
	return !same
}

func (s *stats) view() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll(time.Now().Unix())
	out := Status{Masters: []MasterView{}, Requests: s.requests, Commands: s.commands, Refused: s.refused}
	for _, n := range s.perSecond {
		out.RequestsPerMinute += n
	}
	for addr, m := range s.masters {
		out.Masters = append(out.Masters, MasterView{Address: addr, Since: m.since.UTC(), Requests: m.requests})
	}
	sort.Slice(out.Masters, func(i, j int) bool { return out.Masters[i].Since.Before(out.Masters[j].Since) })
	if s.timeSync != nil {
		t := *s.timeSync
		out.LastTimeSync = &t
	}
	if s.last != nil {
		l := *s.last
		out.LastError = &l
	}
	return out
}
