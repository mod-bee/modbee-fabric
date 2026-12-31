// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// SendStream is the stream a Host method answers on (Open, Browse, Diagnostics, Discover): a gRPC server stream is
// one (package grpchost serves the Host over gRPC), and so is an in-process caller's own.
type SendStream[T any] interface {
	Send(*T) error
	// Context ends when the caller stops.
	Context() context.Context
}

// SubscribeStream is Subscribe's two-way stream: the caller's controls in, the values out.
type SubscribeStream interface {
	Recv() (*pb.SubscriptionCtl, error)
	SendStream[pb.ValueBatch]
}

// Kind is what sort of refusal a Host's error is; a gRPC server answers it with the status code of the same name.
type Kind int

const (
	// Other is an error of no kind of its own (gRPC: Unknown, or the context's code).
	Other Kind = iota
	// InvalidArgument: the request names what the host does not have (a protocol).
	InvalidArgument
	// FailedPrecondition: the request needs what is not so now (an open connection).
	FailedPrecondition
	// Unimplemented: the protocol does not do it (browse, discover).
	Unimplemented
	// Unavailable: the device could not be reached for it.
	Unavailable
	// NotYet: what was waited for had not come when the caller's time was up (gRPC: DeadlineExceeded).
	NotYet
)

// HostError is a Host's refusal of a request, of a kind.
type HostError struct {
	Kind Kind
	Msg  string
}

func (e *HostError) Error() string { return e.Msg }

// KindOf is the kind of the first HostError in err's chain (Other without one).
func KindOf(err error) Kind {
	var he *HostError
	if errors.As(err, &he) {
		return he.Kind
	}
	return Other
}

func hostError(k Kind, msg string) error { return &HostError{Kind: k, Msg: msg} }
