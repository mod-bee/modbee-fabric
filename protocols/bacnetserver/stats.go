// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/otfabric/go-bacnet/bip"
)

// ClientView is one BACnet node that sent to the server lately.
type ClientView struct {
	Address  string    `json:"address"`
	Since    time.Time `json:"since"`
	Requests int64     `json:"requests"`
}

// ErrorView is the last error, and when.
type ErrorView struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// Status is how the server is doing: the nodes that sent to it in the last five minutes, the datagrams it received in
// the last minute and in all, the writes it refused, its COV subscriptions (one per monitored property), the foreign
// devices registered with its BBMD, its objects in an event state other than normal, its last error.
type Status struct {
	Clients           []ClientView `json:"clients"`
	RequestsPerMinute int64        `json:"requestsPerMinute"`
	Requests          int64        `json:"requests"`
	Refused           int64        `json:"refused"`
	COVSubscriptions  int          `json:"covSubscriptions"`
	ForeignDevices    int          `json:"foreignDevices"`
	ActiveEvents      int          `json:"activeEvents"`
	LastTimeSync      *TimeSync    `json:"lastTimeSync"`
	LastError         *ErrorView   `json:"lastError"`
	// SC is the BACnet/SC datalink (nil on BACnet/IP).
	SC *SCStatus `json:"sc"`
}

// TimeSync is the last (UTC)TimeSynchronization a client sent: when, whether it was UTC, and how far its time was from
// the gateway's clock (positive: ahead). The gateway's clock is its system's: the device notes the time, it does not set
// the clock.
type TimeSync struct {
	At       time.Time `json:"at"`
	UTC      bool      `json:"utc"`
	OffsetMs int64     `json:"offsetMs"`
}

type peer struct {
	since, last time.Time
	requests    int64
}

type stats struct {
	mu        sync.Mutex
	timeSync  *TimeSync
	peers     map[string]*peer
	perSecond [60]int64
	second    int64
	requests  int64
	refused   int64
	last      *ErrorView
}

func newStats() *stats { return &stats{peers: map[string]*peer{}} }

// roll moves the minute's window to now (seconds that passed with no datagram count zero).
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

func (s *stats) datagram(from string) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll(now.Unix())
	s.perSecond[s.second%60]++
	s.requests++
	p := s.peers[from]
	if p == nil {
		p = &peer{since: now}
		s.peers[from] = p
	}
	p.last = now
	p.requests++
}

func (s *stats) refuse() {
	s.mu.Lock()
	s.refused++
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

func (s *stats) view(recent time.Duration) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.roll(now.Unix())
	out := Status{Clients: []ClientView{}, Requests: s.requests, Refused: s.refused}
	for _, n := range s.perSecond {
		out.RequestsPerMinute += n
	}
	for addr, p := range s.peers {
		if now.Sub(p.last) > recent {
			delete(s.peers, addr)
			continue
		}
		out.Clients = append(out.Clients, ClientView{Address: addr, Since: p.since.UTC(), Requests: p.requests})
	}
	sort.Slice(out.Clients, func(i, j int) bool { return out.Clients[i].Since.Before(out.Clients[j].Since) })
	if s.last != nil {
		l := *s.last
		out.LastError = &l
	}
	if s.timeSync != nil {
		t := *s.timeSync
		out.LastTimeSync = &t
	}
	return out
}

// synced notes a time synchronization.
func (s *stats) synced(t TimeSync) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timeSync = &t
}

// counting is the server's transport, counting each datagram by the node it came from.
type counting struct {
	bip.Transport
	stats  *stats
	overSC bool
}

func (c counting) Recv(ctx context.Context) (bip.InboundPacket, error) {
	pkt, err := c.Transport.Recv(ctx)
	if err == nil {
		c.stats.datagram(peerText(pkt.ImmediatePeer, c.overSC))
	}
	return pkt, err
}
