// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"io"
	"sync"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// linkStream keeps a link's reasons.
type linkStream struct {
	ctx context.Context
	mu  sync.Mutex
	why []string
}

func (s *linkStream) Context() context.Context { return s.ctx }
func (s *linkStream) Send(e *pb.LinkEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.why = append(s.why, e.String())
	return nil
}
func (s *linkStream) reasons() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.why
}

// valueStream subscribes once and keeps the values that come.
type valueStream struct {
	ctx  context.Context
	ctl  *pb.SubscriptionCtl
	mu   sync.Mutex
	sent bool
	last map[uint32]*pb.Value
	all  []*pb.Value
}

func (s *valueStream) Context() context.Context { return s.ctx }
func (s *valueStream) Recv() (*pb.SubscriptionCtl, error) {
	s.mu.Lock()
	first := !s.sent
	s.sent = true
	s.mu.Unlock()
	if first {
		return s.ctl, nil
	}
	<-s.ctx.Done()
	return nil, io.EOF
}
func (s *valueStream) Send(b *pb.ValueBatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range b.GetValues() {
		s.last[v.GetItemId()] = v
		s.all = append(s.all, v)
	}
	return nil
}
func (s *valueStream) of(id uint32) *pb.Value {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last[id]
}

// had: the item once read this, in good quality.
func (s *valueStream) had(id uint32, want bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.all {
		if b, ok := v.GetV().(*pb.Value_B); ok && v.GetItemId() == id && b.B == want {
			return true
		}
	}
	return false
}
