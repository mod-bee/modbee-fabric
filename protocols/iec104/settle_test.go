// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package iec104

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

type rlinks struct {
	ctx context.Context
	ch  chan *pb.LinkEvent
}

func (l *rlinks) Context() context.Context   { return l.ctx }
func (l *rlinks) Send(e *pb.LinkEvent) error { l.ch <- e; return nil }

// A command called off after it left is still in the line when Settle says that nothing is under way.
func TestSettleWaitsForACalledOffCommand(t *testing.T) {
	ts := startStation(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var hold atomic.Bool
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", ts.port()))
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := a.Read(buf)
					if err != nil {
						b.Close()
						return
					}
					for hold.Load() {
						time.Sleep(5 * time.Millisecond)
					}
					_, _ = b.Write(buf[:n])
				}
			}()
			go func() { _, _ = io.Copy(a, b); a.Close() }()
		}
	}()
	h := drv.NewHost("iec104", "test", New())
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	up := &rlinks{ctx: ctx, ch: make(chan *pb.LinkEvent, 16)}
	cfg := fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"timeoutMs":3000}`, ln.Addr().(*net.TCPAddr).Port)
	go func() {
		_ = h.Open(&pb.ConnectionSpec{ConnectionId: "s", Type: New().Info().GetType(), ConfigJson: cfg}, up)
	}()
	for up2 := false; !up2; {
		select {
		case e := <-up.ch:
			up2 = e.GetState() == pb.LinkState_UP
		case <-time.After(8 * time.Second):
			t.Fatal("not up")
		}
	}
	time.Sleep(300 * time.Millisecond)
	before := len(ts.received())
	hold.Store(true)
	wctx, cancel := context.WithCancel(context.Background())
	began := time.Now()
	go func() {
		w := &pb.WriteItem{Item: item(1, "47/13", pb.WireType_BOOL), Value: drv.ToValue(1, true, 0)}
		r, err := h.Write(wctx, &pb.WriteBatch{ConnectionId: "s", Items: []*pb.WriteItem{w}, TimeoutMs: 4000})
		t.Logf("write gave %v %v", r, err)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	if _, err := h.Settle(context.Background(), &pb.ConnectionRef{ConnectionId: "s"}); err != nil {
		t.Fatal(err)
	}
	settled := time.Since(began)
	at := len(ts.received())
	hold.Store(false)
	time.Sleep(500 * time.Millisecond)
	if after := len(ts.received()); settled < 3*time.Second && after > at {
		t.Fatalf("Settle answered after %s; %d command(s) reached the station after it (before %d)", settled, after-at, before)
	}
	t.Logf("settled %s, commands %d -> %d", settled, at, len(ts.received()))
}
