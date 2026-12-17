// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A connection that fails on its own (no read finds it): the host redials.
type watched struct{ failed chan error }

func (w *watched) Identity(context.Context) (string, error)              { return "", nil }
func (w *watched) Read(context.Context, []*pb.Item) ([]*pb.Value, error) { return nil, nil }
func (w *watched) Write(context.Context, []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	return nil, nil
}
func (w *watched) Close() error         { return nil }
func (w *watched) Failed() <-chan error { return w.failed }

type watchedProto struct{ dials chan *watched }

func (p *watchedProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "w"} }
func (p *watchedProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *watchedProto) Dial(context.Context, string) (Conn, error) {
	c := &watched{failed: make(chan error, 1)}
	p.dials <- c
	return c, nil
}

func TestAConnectionThatFailsOnItsOwnIsRedialled(t *testing.T) {
	p := &watchedProto{dials: make(chan *watched, 4)}
	l := newLink(&pb.ConnectionSpec{ConnectionId: "c", Type: "w"}, p, newDialGate(Reconnect{BackoffBase: 10 * time.Millisecond}))
	go l.run()
	defer l.stop()
	first := <-p.dials
	states := func(want pb.LinkState) {
		t.Helper()
		for deadline := time.After(5 * time.Second); ; {
			select {
			case ev := <-l.events:
				if ev.GetState() == want {
					return
				}
			case <-deadline:
				t.Fatalf("no %s", want)
			}
		}
	}
	states(pb.LinkState_UP)
	first.failed <- errors.New("the station went quiet")
	states(pb.LinkState_RECONNECTING)
	select {
	case <-p.dials:
	case <-time.After(5 * time.Second):
		t.Fatal("not redialled")
	}
	states(pb.LinkState_UP)
}
