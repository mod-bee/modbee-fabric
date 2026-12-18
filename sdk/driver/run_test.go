// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A connection that follows its application's RUN and STOP.
type runConn struct {
	watched
	mu   sync.Mutex
	runs []bool
}

func (c *runConn) SetRun(run bool) {
	c.mu.Lock()
	c.runs = append(c.runs, run)
	c.mu.Unlock()
}

func (c *runConn) told() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]bool(nil), c.runs...)
}

type runProto struct {
	dials chan *runConn
	stops chan bool // AppStopped at each Dial
}

func (p *runProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "r"} }
func (p *runProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *runProto) Dial(ctx context.Context, _ string) (Conn, error) {
	p.stops <- AppStopped(ctx)
	c := &runConn{watched: watched{failed: make(chan error, 1)}}
	p.dials <- c
	return c, nil
}

type events struct {
	ctx context.Context
	ch  chan *pb.LinkEvent
}

func (e events) Send(ev *pb.LinkEvent) error { e.ch <- ev; return nil }
func (e events) Context() context.Context    { return e.ctx }

// SetRun reaches the connection that is open, and a connection dialled while the application stops is dialled so
// (AppStopped), redialled or opened again.
func TestTheApplicationsRunAndStop(t *testing.T) {
	p := &runProto{dials: make(chan *runConn, 4), stops: make(chan bool, 4)}
	h := NewHostWith("t", "1", Reconnect{BackoffBase: 10 * time.Millisecond}, p)
	open := func() (context.CancelFunc, chan struct{}) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = h.Open(&pb.ConnectionSpec{ConnectionId: "c", Type: "r"}, events{ctx, make(chan *pb.LinkEvent, 64)})
		}()
		return cancel, done
	}
	dialled := func(wantStopped bool) *runConn {
		t.Helper()
		select {
		case s := <-p.stops:
			if s != wantStopped {
				t.Fatalf("dialled with AppStopped %v, want %v", s, wantStopped)
			}
			return <-p.dials
		case <-time.After(5 * time.Second):
			t.Fatal("not dialled")
		}
		return nil
	}
	until := func(c *runConn, want ...bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			got := c.told()
			if len(got) == len(want) {
				for i := range got {
					if got[i] != want[i] {
						t.Fatalf("told %v, want %v", got, want)
					}
				}
				return
			}
			if time.Now().After(end) {
				t.Fatalf("told %v, want %v", got, want)
			}
		}
	}

	cancel, done := open()
	first := dialled(false)
	for end := time.Now().Add(5 * time.Second); !h.up("c"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not up")
		}
	}
	h.SetRun("c", false)
	until(first, false)
	first.failed <- context.DeadlineExceeded // redialled: still in STOP
	second := dialled(true)
	time.Sleep(20 * time.Millisecond)
	until(second) // told by Dial's context, not again
	h.SetRun("c", true)
	until(second, true)
	h.SetRun("c", false)
	until(second, true, false)
	cancel()
	<-done
	cancel, done = open() // opened again: still in STOP
	dialled(true)
	cancel()
	<-done
}

// up: the connection's link holds an open connection.
func (h *Host) up(id string) bool {
	h.mu.Lock()
	l := h.links[id]
	h.mu.Unlock()
	if l == nil {
		return false
	}
	c, _ := l.current()
	return c != nil
}
