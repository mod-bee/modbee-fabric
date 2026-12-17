// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"sync"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Store keeps the last report of each address a station sent and passes every new one to the subscriptions listening.
// Every companion standard's driver keeps its station's points in one.
type Store struct {
	mu        sync.Mutex
	last      map[string]Report
	listeners map[int]func(string, Report)
	next      int
}

// NewStore is an empty store.
func NewStore() *Store {
	return &Store{last: map[string]Report{}, listeners: map[int]func(string, Report){}}
}

// Keep stores a report under its key and passes it to the listeners.
func (s *Store) Keep(k string, r Report) {
	s.mu.Lock()
	s.last[k] = r
	ls := make([]func(string, Report), 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	s.mu.Unlock()
	for _, l := range ls {
		l(k, r)
	}
}

// Last is the last report kept under a key.
func (s *Store) Last(k string) (Report, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.last[k]
	return r, ok
}

// Listening: a subscription is listening.
func (s *Store) Listening() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.listeners) > 0
}

// Listen adds a listener of every report kept; the returned func removes it.
func (s *Store) Listen(l func(string, Report)) func() {
	s.mu.Lock()
	id := s.next
	s.next++
	s.listeners[id] = l
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// Follow passes every report of these items on as it arrives, with what is known of them now first. keyOf names an
// item's key (false: the item is not followed). The returned func stops it.
func (s *Store) Follow(items []*pb.Item, keyOf func(*pb.Item) (string, bool), send func([]*pb.Value)) func() {
	byKey := map[string][]*pb.Item{}
	for _, it := range items {
		if k, ok := keyOf(it); ok {
			byKey[k] = append(byKey[k], it)
		}
	}
	stop := s.Listen(func(k string, r Report) {
		var vals []*pb.Value
		for _, it := range byKey[k] {
			vals = append(vals, ValueOf(it, r))
		}
		if len(vals) > 0 {
			send(vals)
		}
	})
	var now []*pb.Value
	s.mu.Lock()
	for k, its := range byKey {
		if r, ok := s.last[k]; ok {
			for _, it := range its {
				now = append(now, ValueOf(it, r))
			}
		}
	}
	s.mu.Unlock()
	if len(now) > 0 {
		send(now)
	}
	return stop
}

// Keys are the keys kept, in no order.
func (s *Store) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.last))
	for k := range s.last {
		out = append(out, k)
	}
	return out
}
