// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package modbus

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/grpc"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// stream is a server stream of the driver host for the test: what it is sent goes to a channel.
type stream[T any] struct {
	grpc.ServerStream
	ctx context.Context
	ch  chan *T
}

func (s *stream[T]) Context() context.Context { return s.ctx }
func (s *stream[T]) Send(m *T) error {
	select {
	case s.ch <- m:
	default:
	}
	return nil
}

// A traced connection's trace carries each request and answer as the device saw them (the gateway's Logs page).
func TestATracedConnectionShowsItsFrames(t *testing.T) {
	_, addr := serve(t, "tcp", nil, nil)
	h := drv.NewHost("modbus", "test", TCP())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg, _ := json.Marshal(hostPort(addr))
	links := &stream[pb.LinkEvent]{ctx: ctx, ch: make(chan *pb.LinkEvent, 16)}
	go func() {
		_ = h.Open(&pb.ConnectionSpec{ConnectionId: "plc1", Type: "modbus-tcp", ConfigJson: string(cfg)}, links)
	}()
	for up := false; !up; {
		select {
		case ev := <-links.ch:
			up = ev.GetState() == pb.LinkState_UP
		case <-time.After(5 * time.Second):
			t.Fatal("the connection did not come up")
		}
	}
	diag := &stream[pb.DiagEvent]{ctx: ctx, ch: make(chan *pb.DiagEvent, 64)}
	go func() { _ = h.Diagnostics(&pb.DiagRequest{ConnectionId: "plc1", LeaseS: 30}, diag) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := h.Read(ctx, &pb.ReadBatch{ConnectionId: "plc1", Items: []*pb.Item{item(1, "holding-register:3", pb.WireType_UINT16)}}); err != nil {
		t.Fatal(err)
	}
	var tx, rx []byte
	for deadline := time.After(3 * time.Second); tx == nil || rx == nil; {
		select {
		case ev := <-diag.ch:
			switch ev.GetDirection() {
			case "tx":
				tx = ev.GetFrame()
			case "rx":
				rx = ev.GetFrame()
			}
		case <-deadline:
			t.Fatalf("no frames: tx %x rx %x", tx, rx)
		}
	}
	if string(tx) != "\x03\x00\x02\x00\x01" || len(rx) != 4 || rx[0] != 3 {
		t.Fatalf("frames: tx %x rx %x", tx, rx)
	}
}
