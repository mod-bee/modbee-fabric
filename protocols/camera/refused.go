// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

// Waits after a refused sign-in. Many cameras lock an account after a few wrong tries, for minutes or until they are
// restarted, and the gateway dials a lost connection again within seconds: a refused sign-in is kept, and not sent
// again before its time.
var refusedWaits = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

const (
	lockedWait = 30 * time.Minute
	maxRefused = 10_000 // sign-ins kept at most
)

// refused is one sign-in a camera did not take.
type refused struct {
	times int
	until time.Time
	why   error
	next  *way // a way it was not tried yet; nil: none is left
}

// way is how a sign-in is sent: the mode, and whether it is timed by the gateway's clock.
type way struct {
	mode signMode
	ours bool
}

// signIns remembers the sign-ins cameras refused, by camera, user and password: another password is tried at once. Of
// those taken it remembers the way.
type signIns struct {
	mu   sync.Mutex
	salt []byte
	kept map[[32]byte]*refused
	ways map[[32]byte]way
	now  func() time.Time
}

func newSignIns() *signIns {
	return &signIns{salt: random(16), kept: map[[32]byte]*refused{}, ways: map[[32]byte]way{}, now: time.Now}
}

// key names a sign-in without holding its password.
func (s *signIns) key(address, user, password string) [32]byte {
	return sha256.Sum256([]byte(strings.Join([]string{string(s.salt), address, user, password}, "\x00")))
}

// held is why a sign-in is not to be tried yet and for how long, or nil.
func (s *signIns) held(k [32]byte) (why error, left time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.kept[k]; r != nil {
		if left := r.until.Sub(s.now()); left > 0 {
			return r.why, left
		}
	}
	return nil, 0
}

// tries is how often this sign-in was refused.
func (s *signIns) tries(k [32]byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.kept[k]; r != nil {
		return r.times
	}
	return 0
}

// leave keeps a way a refused sign-in was not tried yet, for the next try.
func (s *signIns) leave(k [32]byte, by way) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.kept[k]; r != nil {
		r.next = &by
	}
}

// untried is that way, handed out once.
func (s *signIns) untried(k [32]byte) (way, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.kept[k]
	if r == nil || r.next == nil {
		return way{}, false
	}
	by := *r.next
	r.next = nil
	return by, true
}

func (s *signIns) refuse(k [32]byte, why error, locked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.kept[k]
	if r == nil {
		if len(s.kept) >= maxRefused {
			s.forgetOldest()
		}
		r = &refused{}
		s.kept[k] = r
	}
	d := refusedWaits[min(r.times, len(refusedWaits)-1)]
	if locked {
		d = max(d, lockedWait)
	}
	r.times++
	r.why, r.until = why, s.now().Add(d)
}

func (s *signIns) accept(k [32]byte, by way) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kept, k)
	if _, known := s.ways[k]; known || len(s.ways) < maxRefused {
		s.ways[k] = by
	}
}

// taken is the way a sign-in was last taken by its camera.
func (s *signIns) taken(k [32]byte) (way, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	by, known := s.ways[k]
	return by, known
}

func (s *signIns) forgetOldest() {
	var oldest [32]byte
	first := true
	for k, r := range s.kept {
		if first || r.until.Before(s.kept[oldest].until) {
			oldest, first = k, false
		}
	}
	delete(s.kept, oldest)
}
