// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package roles

import (
	"context"
	"io"

	"google.golang.org/protobuf/proto"

	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// localHost is the program's driver host as the client roles call it: its own methods, called in-process as a gRPC
// client called them over the in-memory connection before. Each call runs on a goroutine of its own, which a context
// that ends gives up (the host's method sees its context end too); every message is a copy, so the host and the roles
// never share one (as when each was sent as bytes); a stream holds up to pipeDepth messages each way, then its sender
// waits (back-pressure, as gRPC's flow control).
type localHost struct{ h *driver.Host }

// pipeDepth: messages a stream holds each way before its sender waits.
const pipeDepth = 16

func (l *localHost) ValidateAddress(ctx context.Context, in *pb.AddressCheck) (*pb.AddressResult, error) {
	return call(ctx, in, l.h.ValidateAddress)
}

func (l *localHost) Write(ctx context.Context, in *pb.WriteBatch) (*pb.WriteResult, error) {
	return call(ctx, in, l.h.Write)
}

func (l *localHost) Close(ctx context.Context, in *pb.ConnectionRef) (*pb.Empty, error) {
	return call(ctx, in, l.h.Close)
}

// Open holds a connection open while ctx lasts; its link state comes on the stream.
func (l *localHost) Open(ctx context.Context, spec *pb.ConnectionSpec) (*stream[struct{}, pb.LinkEvent], error) {
	spec = clone(spec)
	return start(ctx, func(h hostSide[struct{}, pb.LinkEvent]) error { return l.h.Open(spec, h) })
}

// Subscribe is the two-way subscription stream: controls sent, values received.
func (l *localHost) Subscribe(ctx context.Context) (*stream[pb.SubscriptionCtl, pb.ValueBatch], error) {
	return start(ctx, func(h hostSide[pb.SubscriptionCtl, pb.ValueBatch]) error { return l.h.Subscribe(h) })
}

func clone[T any](m *T) *T {
	if m == nil {
		return nil
	}
	return any(proto.Clone(any(m).(proto.Message))).(*T)
}

// call runs one request-answer method of the host.
func call[Q, R any](ctx context.Context, in *Q, f func(context.Context, *Q) (*R, error)) (*R, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		r   *R
		err error
	}
	done := make(chan answer, 1)
	in = clone(in)
	go func() {
		r, err := f(hctx, in)
		done <- answer{r, err}
	}()
	select {
	case a := <-done:
		if a.err != nil {
			return nil, a.err
		}
		return clone(a.r), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pipe is one streaming call: Q the caller sends, R the host sends.
type pipe[Q, R any] struct {
	caller context.Context
	ctx    context.Context // the host's: ends with the caller's, or when the host's method returns
	in     chan *Q
	out    chan *R
	done   chan struct{}
	err    error // what the host's method returned, once done is closed
}

// stream is the caller's side of a streaming call.
type stream[Q, R any] struct{ *pipe[Q, R] }

// hostSide is the host's side (driver.SendStream, driver.SubscribeStream).
type hostSide[Q, R any] struct{ *pipe[Q, R] }

func start[Q, R any](ctx context.Context, run func(hostSide[Q, R]) error) (*stream[Q, R], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hctx, cancel := context.WithCancel(ctx)
	p := &pipe[Q, R]{caller: ctx, ctx: hctx, in: make(chan *Q, pipeDepth), out: make(chan *R, pipeDepth), done: make(chan struct{})}
	go func() {
		p.err = run(hostSide[Q, R]{p})
		cancel()
		close(p.done)
	}()
	return &stream[Q, R]{p}, nil
}

// Recv is the host's next message; io.EOF once its method returned well, its error if not, the context's error once
// the caller's context ended.
func (s *stream[Q, R]) Recv() (*R, error) {
	if err := s.caller.Err(); err != nil {
		return nil, err
	}
	select {
	case m := <-s.out:
		return m, nil
	case <-s.done:
		select {
		case m := <-s.out:
			return m, nil
		default:
		}
		if s.err != nil {
			return nil, s.err
		}
		return nil, io.EOF
	case <-s.caller.Done():
		return nil, s.caller.Err()
	}
}

// Send gives the host a message; io.EOF once the call has ended (Recv says how).
func (s *stream[Q, R]) Send(m *Q) error {
	if s.ctx.Err() != nil {
		return io.EOF
	}
	select {
	case s.in <- clone(m):
		return nil
	case <-s.ctx.Done():
		return io.EOF
	}
}

func (h hostSide[Q, R]) Context() context.Context { return h.ctx }

func (h hostSide[Q, R]) Send(m *R) error {
	if err := h.ctx.Err(); err != nil {
		return err
	}
	select {
	case h.out <- clone(m):
		return nil
	case <-h.ctx.Done():
		return h.ctx.Err()
	}
}

func (h hostSide[Q, R]) Recv() (*Q, error) {
	select {
	case m := <-h.in:
		return m, nil
	case <-h.ctx.Done():
		return nil, h.ctx.Err()
	}
}
