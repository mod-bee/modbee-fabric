// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// A connection that counts its closes and takes a moment to close, as a library sending its goodbye does.
type counted struct {
	watched
	closes *atomic.Int32
}

func (c *counted) Close() error {
	time.Sleep(50 * time.Millisecond)
	c.closes.Add(1)
	return nil
}

type countedProto struct {
	closes atomic.Int32
	up     chan struct{}
}

func (p *countedProto) Info() *pb.ProtocolInfo            { return &pb.ProtocolInfo{Type: "c"} }
func (p *countedProto) Validate(*pb.Item) (string, error) { return "", nil }
func (p *countedProto) Dial(context.Context, string) (Conn, error) {
	defer func() { p.up <- struct{}{} }()
	return &counted{watched: watched{failed: make(chan error)}, closes: &p.closes}, nil
}

func TestAStoppingHostClosesEveryConnectionBeforeItReturns(t *testing.T) {
	p := &countedProto{up: make(chan struct{}, 2)}
	h := NewHost("c", "test", p)
	for _, id := range []string{"a", "b"} {
		l := newLink(&pb.ConnectionSpec{ConnectionId: id, Type: "c"}, p, newDialGate(Reconnect{}))
		h.links[id] = l
		go l.run()
		<-p.up
	}
	h.CloseAll(5 * time.Second)
	if got := p.closes.Load(); got != 2 {
		t.Fatalf("closed %d of 2 connections before CloseAll returned", got)
	}
	if len(h.links) != 0 {
		t.Fatalf("%d links left open", len(h.links))
	}
}

func TestCloseReturnsOnceTheConnectionIsClosed(t *testing.T) {
	p := &countedProto{up: make(chan struct{}, 1)}
	h := NewHost("c", "test", p)
	l := newLink(&pb.ConnectionSpec{ConnectionId: "a", Type: "c"}, p, newDialGate(Reconnect{}))
	h.links["a"] = l
	go l.run()
	<-p.up
	if _, err := h.Close(context.Background(), &pb.ConnectionRef{ConnectionId: "a"}); err != nil {
		t.Fatal(err)
	}
	if got := p.closes.Load(); got != 1 {
		t.Fatalf("Close returned with the connection closed %d times, want 1", got)
	}
}

// A connection whose Open stream ended (or that another Open replaced) is retired: a host stopping right after still
// waits for it to close.
func TestAStoppingHostWaitsForARetiredConnection(t *testing.T) {
	p := &countedProto{up: make(chan struct{}, 1)}
	h := NewHost("c", "test", p)
	l := newLink(&pb.ConnectionSpec{ConnectionId: "a", Type: "c"}, p, newDialGate(Reconnect{}))
	go l.run()
	<-p.up
	h.retire(l)
	h.CloseAll(5 * time.Second)
	if got := p.closes.Load(); got != 1 {
		t.Fatalf("CloseAll returned with the retired connection closed %d times, want 1", got)
	}
}
